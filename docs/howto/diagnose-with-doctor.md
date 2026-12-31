# Diagnosing with doctor

This guide shows you how to use `lxm doctor` to check that your environment can run lxm, and to spot manifests that are not yet on the v2 schema.

## Prerequisites

* lxm installed ([Installation](../getting-started/installation.md))

## 1. Run doctor against your LXD or Incus host

`lxm doctor` runs a set of read-only environment and provider capability checks. From a directory with no YAML files (so nothing gets scanned), with the daemon reachable:

```text
$ lxm doctor
Running lxm doctor diagnostic checks...
[OK] LXD socket reachable
[OK] provider network_acl extension
[OK] bridge network ACL capability (probe create/delete)
[INFO] provider reports OVN support (compiled in; does not mean OVN is running)
[SKIP] provider OVN chassis capability (OVN not installed or no chassis detected)
[OK] lxd group membership
[OK] Kernel idmapped mounts support
[WARN] KVM hardware virtualization (permission denied)
Warning: /dev/kvm is present but not accessible — add your user to the kvm group: sudo usermod -aG kvm $USER (then log in again)
$ echo $?
0
```

* **LXD/Incus socket reachable** — lxm can talk to the provider daemon. The line names the provider lxm resolved (`[OK] LXD socket reachable` or `[OK] Incus socket reachable`, issue #73).
* **provider network_acl extension** — the daemon supports network ACLs. `lxm` also runs a live, non-destructive probe creating and deleting a temporary throwaway ACL to verify bridge ACL support.
* **provider reports OVN support** — the daemon binary was built with OVN. This is informational (`[INFO]`, not `[OK]`): it does not mean a chassis is configured or running. Doctor only runs a functional OVN probe when it has positive chassis evidence — an existing network of type `ovn`, or an active `ovn-controller` on this host when the provider is local. Without that evidence it prints `[SKIP] provider OVN chassis capability (OVN not installed or no chassis detected)` and leaves OVS/OVN alone. With evidence, and when an active IPv4-bearing uplink bridge (e.g. `lxdbr0`/`incusbr0`) exists, it creates and deletes a throwaway OVN switch to verify OVS/OVN database connectivity and chassis health without leaving dangling resources; that check passes as `[OK] provider OVN network capability (probe create/delete)`.
* **lxd / incus-admin group membership** — your user is in the group that grants daemon access for the *resolved* provider: `lxd` for LXD, `incus-admin` for Incus (or is root). On an invocation that targets a remote endpoint the check is host-local, so it reports `[SKIP] Provider group membership (host-local check; this invocation targets a remote endpoint)` instead of a misleading warning.
* **Kernel idmapped mounts support** — `/proc/self/uid_map` exists, which idmapped host mounts need.
* **KVM hardware virtualization** — `/dev/kvm` is accessible for hardware-accelerated VMs (`type: vm`). Doctor separates the two failure modes instead of lumping them together: `/dev/kvm` missing (`[WARN] KVM hardware virtualization (/dev/kvm missing)`) points at the kvm kernel module and VT-x/AMD-V, while a device that exists but cannot be opened (`[WARN] KVM hardware virtualization (permission denied)`) points at kvm group membership.

Warnings do **not** change the exit code. `[SKIP]` lines never do either: they say doctor could not safely run an optional probe.

!!! note

    Doctor checks the provider connection and host capabilities; it does **not** probe the
    `hosts:`/`ovs.hosts:` transports or your right to change kernel state. Host-route failures
    (no `CAP_NET_ADMIN`, missing `ip`, BatchMode ssh problems) surface on `lxm plan`/`lxm apply`
    with an explanatory hint — see
    [Host-route command or permission failures](../troubleshooting.md#host-route-command-or-permission-failures).

## 2. Check the manifest side

Point doctor at a fleet directory to check that every manifest is on the v2 schema. It scans `*.yaml`/`*.yml` in the directory (not subdirectories), skips files that are not lxm manifests, and warns about legacy v1 configs:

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

Use `--skip-remote` when you only want the local checks (for example, on a CI runner with no LXD
socket). It replaces the socket check with `[SKIP] Remote provider socket check skipped`; because no
provider was resolved, the group check reports `[SKIP] Provider group membership (provider type
unknown)`.

## 3. Read the warnings

The warning shapes you will see, and what they actually mean:

* **`[INFO] provider reports OVN support (compiled in; does not mean OVN is running)`** — the provider daemon has OVN compiled in. Not a problem, and not proof OVN works.
* **`[SKIP] provider OVN chassis capability (OVN not installed or no chassis detected)`** — there is no live `ovn` network and no local `ovn-controller`, so doctor skipped the functional OVN probe. No warning is emitted.
* **`[WARN] provider OVN chassis capability (no chassis detected)`** — OVN is compiled in but the throwaway switch failed because the uplink has no OVN route, which means no OVN chassis is serving the cluster. The warning text carries the daemon error.
* **`[WARN] provider OVN chassis capability (probe failed)`** — a chassis was detected but the throwaway probe failed for another reason (for example an OVS/OVN database connection error).
* **`[INFO] provider network_ovn extension not present (OVN vswitches unavailable)`** — informative note if OVN is not installed or enabled in the provider. Standard Linux bridges still work normally.
* **`[WARN] KVM hardware virtualization (/dev/kvm missing)`** — `/dev/kvm` does not exist. Load the kvm module for your CPU (`kvm_intel` or `kvm_amd`) and make sure VT-x/AMD-V is enabled in BIOS.
* **`[WARN] KVM hardware virtualization (permission denied)`** — `/dev/kvm` exists but your user cannot open it. Add yourself to the `kvm` group: `sudo usermod -aG kvm $USER`, then log in again.
* **`[WARN] provider network_acl extension`** — provider daemon lacks the `network_acl` extension; `network_policy` (vswitches groups) will be unavailable.
* **`[WARN] Incus 6.0.x on Linux 7.0+ AppArmor label stacking`** — the connected Incus 6.0.x server runs on a Linux 7+ host with AppArmor enabled, and its container profiles can deny intra-container `signal(2)`/`ptrace(2)` peer checks with `EACCES` (issue #73). The warning names the scoped `raw.apparmor` mitigation; see [Troubleshooting](../troubleshooting.md#incus-60x-on-linux-7-apparmor-eacces-issue-73). On a remote endpoint, where AppArmor state cannot be inspected, the same combination prints `[INFO] … (AppArmor state cannot be verified on a remote endpoint)` instead.
* **`Un-migrated config (missing schema: lxm/config/v2): <file>`** — a manifest with no `schema:` field (v1 or legacy). It loads on the v1-compat surface but skips v2 validation. Fix with `lxm compile` (see [Migrating from lxm v1](migrate-v1.md)).
* **`Config <file> fails to load: ...`** — a manifest that declares `schema: lxm/config/v2` but does not load cleanly. The message carries the real load error.

## 4. Drive doctor from automation

`lxm doctor --format json` keeps the same checks but exposes them as data. The envelope carries one
`checks[]` entry per line — `{"status": "OK"|"WARN"|"SKIP"|"INFO", "message": "…"}` — and actionable
findings also land in `warnings[]`:

```bash
# fail a pipeline if any warning-level check fired
lxm doctor --format json | jq -e '[.checks[] | select(.status == "WARN")] | length == 0'

# list what could not be checked
lxm doctor --format json | jq -r '.checks[] | select(.status == "SKIP") | .message'
```

Text output keeps the historical `[OK] …` line format; JSON consumers should read `checks[]`, not
parse text. Warnings and `SKIP`/`INFO` lines never change the exit code (`0` unless the provider
socket is unreachable when `--skip-remote` is not set).

What doctor deliberately does **not** warn about:

* **`base: true` files** (e.g. `_base.yaml`) — they declare `schema: lxm/config/v2` and are intentionally not standalone-loadable (no `name`), so they are not "un-migrated".
* **Non-lxm YAML** (e.g. `mkdocs.yml`, `.goreleaser.yml`, `Taskfile.yml`) — files without a schema, `name`, `image`, or `base` are not lxm manifests and are skipped entirely.

## When things go wrong

| Output | Meaning | Fix |
|---|---|---|
| `Error: Failed to connect to LXD: ...` (exit 4) | LXD/Incus daemon not running or socket missing | Start provider (`snap start lxd` or `systemctl start incus`), or set `LXD_SOCKET`/`INCUS_SOCKET` if non-standard. |
| `[WARN] lxd group membership` | Your user is not in the provider group | `sudo usermod -aG lxd "$USER"` (or `incus-admin`), then log out/in. |
| `[SKIP] Provider group membership …` | The group is host-local, and this invocation targets a remote endpoint (or `--skip-remote` left the provider unresolved) | Run doctor on the server host for the group check; this SKIP is not a failure. |
| `[WARN] Incus 6.0.x on Linux 7.0+ AppArmor label stacking` | Incus 6.0.x + Linux 7+ + AppArmor; container peer checks can hit `EACCES` | Add the scoped `raw.apparmor` rules the warning names (see [Troubleshooting](../troubleshooting.md#incus-60x-on-linux-7-apparmor-eacces-issue-73)). |
| `[WARN] Kernel idmapped mounts support` | `/proc/self/uid_map` absent | Kernel does not support idmapped mounts; older kernels (pre-5.12) are affected. |
| `[WARN] provider OVN chassis capability (no chassis detected)` | OVN is compiled in but no chassis serves the uplink | Check OVN services and chassis registration (`systemctl status ovn-controller`), or switch to `type: bridge` if you do not need OVN. |
| `[WARN] provider OVN chassis capability (probe failed)` | OVS/OVN service or database unreachable | Check Open vSwitch and OVN services (`systemctl status ovn-controller ovs-vswitchd`). |
| `[WARN] KVM hardware virtualization (/dev/kvm missing)` | Kernel virtualization module not loaded, or VT-x/AMD-V disabled | Load `kvm_intel`/`kvm_amd` and enable virtualization in BIOS. |
| `[WARN] KVM hardware virtualization (permission denied)` | `/dev/kvm` exists but your user cannot open it | `sudo usermod -aG kvm "$USER"`, then log out/in. |
| `Config ... fails to load: resolved schema validation failed` | A v2 manifest does not validate | Read the load error and fix the manifest (missing field, invalid value). |

## Next steps

* [Migrating from lxm v1](migrate-v1.md) — fix the real "un-migrated" warnings.
* [Installation](../getting-started/installation.md) — the environment prerequisites doctor verifies.
* [CLI Reference](../reference/cli.md#lxm-doctor) — the doctor command reference.
