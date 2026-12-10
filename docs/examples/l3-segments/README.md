# Per-node L3 segments example (issues #45/#46)

A two-member topology where each node runs its own IP subnet and the hosts route
between the segments:

```text
member lab    10.99.11.0/24  (l3-lab,   gateway 10.99.11.1)
member node2  10.99.12.0/24  (l3-node2, gateway 10.99.12.1)
route on lab      10.99.13.0/24 via 10.30.1.107   (explicit host_routes entry)
```

`_base.yaml` declares the fleet transport registry (`hosts:`), the two
member-homed vswitches and one explicit host route. `l3-lab.yaml` and
`l3-node2.yaml` are the per-member instance manifests.

## Important: one invocation resolves one target

`target: lab` and `target: node2` cannot coexist in a single `lxm plan/apply`
invocation — lxm resolves exactly one provider target per run (the CLI error
says how to split). A real fleet therefore applies this example **once per
member**:

```bash
mkdir -p fleet/lab fleet/node2
cp _base.yaml l3-lab.yaml   fleet/lab/
cp _base.yaml l3-node2.yaml fleet/node2/
lxm apply fleet/lab         # resolves target: lab
lxm apply fleet/node2       # resolves target: node2
```

The manifests here are compile-gated (`lxm compile docs/examples/l3-segments/`);
they are not planned in CI because that needs a real two-member cluster. The
`target:` lines are intentionally comments so the directory as shipped is a
single compilable unit.

## What lxm does

* The Incus networks `l3-lab`/`l3-node2` are created cluster-wide (Incus has no
  member-local managed network), but their **routing home** is the named member.
* On every other member lxm installs a managed override route
  `<subnet> via <home member underlay>` (kernel `proto 88`), replacing the
  connected route so cross-host traffic is forwarded instead of black-holed.
* The explicit `host_routes` entry adds a route that no segment implies. Its
  `members: [lab, node2]` is also the cleanup scope: removing the route from the
  manifest still plans its deletion on those members.
* `hosts:` supplies the privileged transport lxm uses for `ip route` (local or
  key-based ssh; no sudo injection). `lab: local` is identity-checked (issue
  #51): it only works when lxm runs on member `lab`; substitute
  `lab: ssh://root@<lab-address>` when running from another machine. See
  `docs/howto/manage-host-routes.md`.
