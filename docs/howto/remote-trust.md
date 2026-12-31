# Securing remote trust

This guide shows you how to connect lxm to a remote LXD or Incus endpoint safely: pin the server
certificate instead of trusting whatever answers, give each remote its own client certificate,
inspect certificate expiry, and rotate a certificate without losing access.

## Prerequisites

* lxm installed ([Installation](../getting-started/installation.md))
* A reachable LXD/Incus HTTPS endpoint and an admin who can add a client certificate to its trust
  store (`lxc config trust add` / `incus config trust add`, or a trust token)
* The [`lxm remote`](../reference/cli.md#lxm-remote) command reference in mind

## Steps

### 1. Add the remote with an explicit server trust decision

`lxm remote add` discovers the server certificate for an HTTPS endpoint, but it never trusts it
silently. You must choose one of three opt-ins:

| Opt-in | Use it when |
|---|---|
| interactive `yes/no` prompt | You are at a terminal and want to read the fingerprint. |
| `--server-fingerprint <sha256>` | **Recommended for automation and shared setups**: pin the expected certificate before anything is enrolled. |
| `--accept-certificate` / `-y` | You accept the discovered certificate without comparing a pin (trust-on-first-use). |

```console
$ lxm remote add prod https://10.30.1.20:8443 --server-fingerprint <sha256> --provider incus --project default --token <token>
```

The fingerprint is the SHA-256 of the server certificate's DER bytes. Plain hex or colon-separated
hex is accepted, in any case (`3F:2A:...`), and a wrong-length or non-hex value is a usage error
(exit `2`). A value that does not match the certificate the server actually presents aborts with
exit `4` **before** the certificate or any client key is saved. On success the command prints
`Remote "<name>" added successfully (<address>).`

!!! warning

    A non-interactive `lxm remote add` **without** any of the three opt-ins fails closed with exit
    `2`:

    ```text
    Error: refusing to trust an unverified server certificate in non-interactive mode; pass --server-fingerprint <sha256> to pin the expected certificate, --accept-certificate to explicitly trust the discovered one, or --insecure (not recommended)
    ```

    This is deliberate (issue #74): scripted trust-on-first-use is how a man-in-the-middle gets
    enrolled. Add `--server-fingerprint` to CI jobs and provisioning scripts.

`--insecure` disables TLS verification entirely and cannot be combined with
`--server-fingerprint`, `--accept-certificate`, or `--token` (exit `2`) — a trust token sent over an
unverified connection can be captured.

### 2. Give the remote its own client certificate

By default every remote shares `~/.config/lxm/client.crt` / `client.key`. That is convenient, but
rotating the shared pair breaks trust for every remote that uses it. Prefer a dedicated pair per
remote:

```console
$ lxm remote add prod https://10.30.1.20:8443 --server-fingerprint <sha256> --per-remote-cert --cert-validity 365d
```

* `--per-remote-cert` generates an ECDSA P-384 pair under `<config>/certs/<remote>.crt` and
  `<remote>.key` (key mode `0600`) and records both paths in `remotes.yaml`.
* `--cert-validity` controls the generated lifetime (`365d`, `8760h`); the default is `3650d`
  (10 years). The value is clamped to 1 day – 3650 days; invalid values are exit `2`.
* `--client-cert PATH --client-key PATH` reuses an existing pair instead of generating one (both
  flags are required together; the key must not be group/other-readable).

Client-certificate flags only apply to `https://` remotes, and `--per-remote-cert` cannot be
combined with `--client-cert`/`--client-key`.

### 3. Inspect certificate paths and expiry

```console
$ lxm remote cert-status
REMOTE  SOURCE      COMMON NAME      NOT AFTER             DAYS  STATE  CERTIFICATE
lab     shared      lxm-buildhost    2036-12-28T09:27:02Z  3649  ok     /home/me/.config/lxm/client.crt
prod    per-remote  lxm-prod-client  2028-02-04T09:27:02Z  399   ok     /home/me/.config/lxm/certs/prod.crt
```

`SOURCE` is `per-remote` or `shared`. The command exits `0` even when a certificate is expired
(expiry is a report, not a failure); `STATE` shows `EXPIRED` or `EXPIRING` (under 30 days) and a
warning is emitted. Restrict it to one remote with `lxm remote cert-status <name>`; an unknown name
is exit `5`.

For automation, use `--format json`: one envelope with `remote_certificates[]` carrying `remote`,
`certificate`, `key`, `source`, `common_name`, `not_before`, `not_after`, `days_remaining`,
`expired`, and `server_fingerprint` (see
[Results & Exit Codes](../reference/results-and-exit-codes.md#remote-certificate-fields-issue-74)).

### 4. Rotate a per-remote certificate safely

```console
$ lxm remote rotate-cert prod --force --cert-validity 365d
```

`--force` is required: the command replaces the credential files. On success the text output names
the new certificate path, the previous pair kept as
`<name>.crt.bak.<unixts>` / `<name>.key.bak.<unixts>`, and the server trust record the replacement
inherited (fingerprint, `restricted`, `projects`), then reminds you to remove the old certificate
from the server's trust store.

`rotate-cert` is ordered for safety: the **current** (still trusted) certificate enrolls the
replacement on the server first — copying its trust record so a restricted credential never
silently becomes full-admin — and the local pair is swapped only after the server accepted the
replacement. If enrollment fails, the local pair is unchanged (exit `4`). The previous files are
kept next to the new pair as `<name>.crt.bak.<unixts>` and are never deleted silently.

!!! warning

    Rotating a remote that uses the **shared** `~/.config/lxm/client.{crt,key}` pair is refused in
    this release (exit `2`): the same pair authenticates every remote that has no per-remote pair,
    so rotating it would break them all at once. Re-add the remote with `--per-remote-cert` to opt
    in to rotation.

    ```console
    $ lxm remote rotate-cert lab
    Error: remote "lab" uses the shared client certificate; rotating it would affect every remote that shares it. Re-add the remote with --per-remote-cert to get a rotatable credential
    $ echo $?
    2
    ```

After rotation the server still trusts the **old** certificate, so finish the job:

1. Add the new certificate to the server's trust store, for example
   `lxc config trust add /home/me/.config/lxm/certs/prod.crt` (Incus:
   `incus config trust add …`), or re-add the remote with a trust token.
2. Verify with `lxm remote cert-status prod` and a real request such as `lxm --remote prod list`.
3. Remove the old certificate from the server's trust store (`lxc config trust remove <fingerprint>`
   / `incus config trust remove <fingerprint>`). lxm does not do this for you.

## Verify

```console
$ lxm remote cert-status prod
$ echo $?
0
$ lxm --remote prod list
```

A successful `cert-status` (exit `0`, `STATE=ok`) plus a provider request through the remote proves
the certificate is present, unexpired, and accepted by the server. Pin the same fingerprint in
`remotes.yaml` so later connections keep verifying the server identity.

## When things go wrong

| Symptom | Cause | Fix |
|---|---|---|
| `refusing to trust an unverified server certificate in non-interactive mode` (exit `2`) | No trust opt-in and stdin is not a terminal | Pass `--server-fingerprint <sha256>`, `--accept-certificate`, or run interactively. |
| `verifying server fingerprint at …: …` (exit `4`) | The pinned fingerprint does not match the served certificate (wrong host, renewed certificate, MITM) | Confirm the server certificate out of band, then re-run with the correct pin. Nothing was saved. |
| `--insecure cannot be combined with --server-fingerprint or --accept-certificate` | Contradictory trust flags | Choose exactly one trust mode. |
| `remote "x" uses the shared client certificate; rotating it would affect every remote that shares it` (exit `2`) | `rotate-cert` on a shared-pair remote | Re-add the remote with `--per-remote-cert`, then rotate. |
| `server did not accept the replacement certificate (local pair unchanged)` (exit `4`) | Server rejected enrollment (trust store full/restricted, token/CA rules, unreachable) | Fix server trust, re-run; the old pair still works. |
| `STATE=EXPIRED` in `cert-status` | Client certificate passed `not_after` | Rotate (per-remote) or re-add with a fresh pair; expiry does not itself change the exit code. |
| `client key "…" is accessible by group/other (mode 0644)` | Key file permissions too open | `chmod 600` the key; lxm refuses a key that other users can read. |

## Next steps

* [CLI reference — `lxm remote`](../reference/cli.md#lxm-remote) — every flag and exit code.
* [Results & Exit Codes — Remote certificate fields](../reference/results-and-exit-codes.md#remote-certificate-fields-issue-74) — the JSON contract.
* [Troubleshooting](../troubleshooting.md) — certificate and trust failures.
