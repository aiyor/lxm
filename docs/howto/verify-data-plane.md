# Verifying the Routing Data Plane

This guide shows you how to declare routing intent for your fleet and check whether the live data
plane actually honours it. You use two kinds of checks: **static** checks, which read only the
manifests and warn about risky topologies, and **live** probes, which run inside your instances and
verify that BGP sessions, originated prefixes and packet sizes really work. Use this when your
fleet runs FRR and you want failures reported before they break traffic.

## Prerequisites

* lxm installed ([Installation](../getting-started/installation.md))
* A fleet whose manifests you have applied ([Authoring Manifests](author-manifests.md),
  [Configuring Networking](configure-networking.md))
* FRR installed **inside the instances** (an image with FRR, or a cloud-init/recipe install step).
  The live BGP probes need `vtysh`; the payload and reachability probes need `ping`
  (`iputils-ping`). lxm does not install or manage FRR.
* The FRR daemons configured and running inside each instance. Routing configuration is yours —
  lxm only observes the result.
* Read access to the target instances through the same LXD/Incus connection lxm uses. Both local
  and remote providers work; nothing needs to be exposed on the provider host.

!!! note

    Live probes run as **root** inside the target instance. They are read-only observations: they
    start no daemons and write no configuration. Nothing is changed, so verification is safe to run
    against a production fleet.

## Steps

### 1. Declare routing intent in each instance manifest

Describe how each instance participates in the fabric. The declaration is intent for the checks
only; lxm never generates FRR configuration from it.

```yaml
schema: lxm/config/v2
include:
  - _base.yaml
name: rr-01
image: ubuntu:22.04
routing:
  daemon: frr
  role: reflector
  local_as: 65000
  router_id: 10.80.0.2
  peers:
    - address: 10.81.0.3
      remote_as: 65000
      role: client
      next_hop_self: true
  originate:
    - 10.255.0.1/32
networks:
  - name: eth0
    ipv4: 10.80.0.2
    parent: transit
```

Each speaker declares the session from its own side:

```yaml
name: speaker-01
routing:
  daemon: frr
  role: speaker
  local_as: 65000
  router_id: 10.81.0.3
  peers:
    - address: 10.80.0.2
      remote_as: 65000
      role: reflector
  originate:
    - 10.255.0.2/32
networks:
  - name: eth0
    ipv4: 10.81.0.3
    parent: compute
```

The field-by-field schema is in the repository's `ROUTING-SPEC.md` §3. The values that matter most
for the checks:

* `role:` classifies the instance (`speaker` or `reflector`).
* `peers[].role:` annotates the far side of a session (`reflector`, `client` or `peer`).
* `peers[].next_hop_self:` records whether the session rewrites the next hop. Reflectors and clients
  on different segments need it.
* `originate:` lists the prefixes the instance expects to advertise.

### 2. Declare the assertions in a base manifest

Assertions are fleet-scoped: put them in a base manifest that your instances include. The
`from:`/`to:` instance names are resolved against the fleet, so a typo is a static warning, not a
silent skip.

```yaml
schema: lxm/config/v2
base: true
assertions:
  - name: fabric-icmp
    type: reachability
    from: speaker-01
    to: speaker-02
  - name: bgp-session-rr
    type: bgp-peer
    from: speaker-01
    peer: 10.80.0.2
    remote_as: 65000
    min_prefixes: 2
  - name: speaker-learns-peer-loopback
    type: bgp-rib-failure
    from: speaker-01
    prefix: 10.255.0.3/32
  - name: rr-to-speaker-mtu
    type: path-mtu
    from: rr-01
    to: speaker-01
    mtu: 1500
```

* The `type:` can often be inferred from the fields — see `ROUTING-SPEC.md` §3.3.
  `bgp-rib-failure` must always be written explicitly.
* `severity:` defaults to `error`, which fails `lxm verify` when the probe drifts. Use
  `severity: warn` for advisory checks.
* `timeout:` defaults to `10s` and bounds one probe.
* If the same assertion name appears in several included manifests with the same spec, it is
  evaluated once; conflicting specs are rejected when the manifests load.

The complete example lives in `docs/examples/routing/`: one base file
([`_base.yaml`](../examples/routing/_base.yaml)) with two vswitches and six assertions, plus
`rr-01.yaml`, `speaker-01.yaml` and `speaker-02.yaml`.

### 3. Preview the static checks with lxm plan

`lxm plan` evaluates the manifest-only checks and prints the findings after the plan; they never
change the plan or its exit code.

```text
$ lxm plan docs/examples/routing/
Plan: 5 to create, 0 to update, 0 to recreate, 0 to delete, 0 noop across 3 manifest(s)
Network: 2 step(s)
  create_vswitch transit
  create_vswitch compute
Checks: 1 static
WARN [routing] routing/single-reflector: single route reflector rr-01 is a control-plane SPOF for 2 client(s); at 3–4 nodes prefer full-mesh iBGP or eBGP to every border, at larger sizes run at least two reflectors with the same cluster-id
```

The excerpt above is real output for the example manifests; the headline folds the two network
creates into `to create` (3 instance creates + 2 vswitch creates), and a plan on a host that still
has undeclared networks also prints unrelated "left unmanaged" warnings. The routing checks are the
`Checks:` block. A clean fabric prints no `Checks:` block at all.

### 4. Run the live probes with lxm verify

```text
$ lxm verify docs/examples/routing/
Running 6 data-plane check(s) against live fleet...
WARN [routing] routing/single-reflector: single route reflector rr-01 is a control-plane SPOF for 2 client(s); at 3–4 nodes prefer full-mesh iBGP or eBGP to every border, at larger sizes run at least two reflectors with the same cluster-id
OK   [rt-assertion] assertion/fabric-icmp: ICMP reachable from speaker-01 to 10.81.0.4
OK   [rt-assertion] assertion/bgp-session-rr: peer 10.80.0.2 Established (PfxRcd=2)
OK   [rt-assertion] assertion/rr-originates-loopback: originated 10.255.0.1/32 is present in the RIB and the BGP table
OK   [rt-assertion] assertion/speaker-learns-peer-loopback: BGP route 10.255.0.3/32 learned at speaker-01 with a usable path
WARN [rt-assertion] assertion/speaker-route-diversity: only 1 path(s) available (expected >= 2); the topology cannot exercise path selection or a path was withdrawn
OK   [rt-assertion] assertion/rr-to-speaker-mtu: MTU/payload end-to-end usable
```

!!! note

    This block is illustrative: it shows the expected result for the example on a converged fabric
    where FRR is installed. Probe messages and counts depend on your topology, and a probe you
    cannot run is reported as `skip`, never as `ok`. Run the command against your own fleet to see
    the real report.

`lxm apply` runs these probes once after a successful apply, too: a failing assertion makes the
apply exit `8` (`ASSERTION_FAILED`) without rolling back the applied state. `lxm verify` re-runs
them read-only whenever you want.

Useful flags:

* `--static-only` — report the static checks only; run no probes.
* `--skip-static` — skip the static checks; run only the declared assertions.
* `--dry-run` — same as static-only, and says so.
* `--format json` — emit the results as machine-readable JSON for CI.

### 5. Read the results

Each line starts with the status:

| Status | Meaning | Fails `lxm verify`? |
| :-- | :-- | :-- |
| `OK` | The declared intent is observed on the live instance. | no |
| `FAIL` | The probe ran and the declared intent is not met (`drift`). | yes, unless `severity: warn` |
| `WARN` | An advisory finding: a static topology risk, or a `severity: warn` drift. | no |
| `SKIP` | The probe could not run; the message gives the reason (missing `vtysh`, missing `ping`, unreachable instance). | no |

A `skip` is never a pass. If the report says `vtysh is not available inside <instance>`, the image
does not ship FRR — the assertion was not evaluated.

### 6. Make advisory assertions non-blocking

Some findings are worth reporting without failing the run. The example's `path-diversity` check is
one: a single-reflector fabric reflects exactly one path, so the diversity bar cannot be met. Set
`severity: warn` on such assertions:

```yaml
  - name: speaker-route-diversity
    type: path-diversity
    from: speaker-01
    prefix: 10.255.0.3/32
    min_paths: 2
    severity: warn
```

The line prints as `WARN`, the finding is visible in the report and in JSON, and the command exits
`0`.

## Verify

Check the static layer without touching the instances:

```text
$ lxm verify --static-only docs/examples/routing/
Running static topology checks only (--static-only); 6 live assertion(s) not run
WARN [routing] routing/single-reflector: single route reflector rr-01 is a control-plane SPOF for 2 client(s); at 3–4 nodes prefer full-mesh iBGP or eBGP to every border, at larger sizes run at least two reflectors with the same cluster-id
$ echo $?
0
```

Static findings are advisory, so they exit `0`. Then run the full verification on the live fleet;
on a converged fabric it prints the per-check report shown in step 4 and exits `0`:

```text
$ lxm verify docs/examples/routing/
$ echo $?
0
```

Exit code `0` means every assertion either passed or was reported as a skip/warn. A
`severity: error` drift makes the command exit `8` (`ASSERTION_FAILED`), with a summary similar to
`Error: 1 data-plane check(s) failed`; the per-check lines above it name the failing assertion.

## When things go wrong

| Symptom | Cause | Fix |
| :-- | :-- | :-- |
| `SKIP … vtysh is not available inside <instance>` | FRR (or just `vtysh`) is not installed in the instance image. | Add FRR to the image or cloud-init/recipe; re-apply. |
| `SKIP … ping is not available inside <instance>` | `ping` is missing (minimal image). | Install `iputils-ping` in the image. |
| `FAIL … routing daemon not reachable inside <instance> (is FRR running?)` | `vtysh` exists but the FRR daemons are down. | Start FRR inside the instance; lxm does not manage daemons. |
| `FAIL … peer <addr> not found in the BGP summary` | The neighbour address in `peer:` does not match a configured session. | Compare `vtysh -c "show bgp summary"` inside the instance with the manifest. |
| `FAIL … session Established but PfxRcd=<n>` | The session is up but a route filter is rejecting routes. | Inspect the FRR neighbour's policy; raise or fix `min_prefixes` if the expectation was wrong. |
| `FAIL … route accepted into the BGP table but not usable` | Reflected next hop is unreachable — usually a missing `next_hop_self`. | Set `next_hop_self: true` on the reflector's client sessions, or put both ends on one segment. |
| `FAIL … payload probe failed: path MTU is below the declared value` | A segment on the path has a smaller MTU than declared. | Align the vswitch MTUs or lower the assertion's `mtu:` to the real value. |
| `FAIL … no BGP route for <prefix> learned` | The prefix was not advertised (origination or filter issue). | Check `bgp-originate` on the originating instance first. |
| `WARN … single route reflector` | The fabric has one reflector and three or more routing instances. | Run at least two reflectors and peer every client with both. |
| `WARN … assertion <name>: from/to <instance> is not a declared instance` | A typo in `from:`/`to:` — the probe would only ever skip. | Fix the reference to match a `name:` in the fleet. |
| `Error: no manifests found in target` | The path is wrong, or the directory contains only `_`-prefixed base files. | Pass the directory containing the leaf manifests. |

For connection and permission problems with the provider itself, see
[Troubleshooting](../troubleshooting.md).

## Next steps

* Authoritative behaviour and every check/message: `ROUTING-SPEC.md` in the repository root.
* The manifest fields in the reference: [Manifest Reference](../reference/manifest.md).
* Exit codes and JSON output: [Results and Exit Codes](../reference/results-and-exit-codes.md).
* Segment and MTU planning: [Configuring Networking](configure-networking.md).
