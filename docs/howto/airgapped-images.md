# Run lxm on an airgapped cluster

This guide shows you how to launch containers and VMs on a provider that has no route to the
internet. lxm reads every `image:` reference as a local image identity and only fetches when you use
a `remote:alias` form — so on a disconnected cluster you seed the provider's image store once and
reference those images with `local:`. You can also build golden images locally (a pre-configured
base with your toolchain) and retire superseded ones without ever touching an image server.

## Prerequisites

* lxm installed ([Installation](../getting-started/installation.md))
* A provider you can reach from a connected host at least once (a laptop on the lab network is enough)
* The [image reference rules](../reference/manifest.md#image) in mind

## Why `ubuntu:24.04` fails on an airgapped cluster

`ubuntu:24.04` is a **remote** reference: the part before the colon names a simplestreams server. If the provider cannot reach that server, the fetch fails before any container is created. A local image that already exists in the provider's store is not referenced by that string.

lxm supports three local-only forms, all of which never touch a remote:

| Reference | Meaning |
|---|---|
| `image: afa7339f0b6f` | fingerprint present in the provider's store |
| `image: my-alias` | local alias present in the provider's store |
| `image: local:afa7339f0b6f` / `image: local:my-alias` | **explicitly** provider-local; never resolved through `image_remotes` |

Use `local:` when you want the manifest to say out loud that the image must already be present. It is the recommended form for airgapped fleets.

## Steps

### 1. Inspect what the provider already has

Run this from a host that can reach the provider (over mTLS or the local socket):

```console
$ lxm image list
FINGERPRINT       TYPE       ARCH   OS            ALIASES
afa7339f0b6f      container  x86_64 Ubuntu/noble  -
```

If the image you need is listed, skip to step 3 and use its fingerprint.

### 2. Seed the provider from a connected host

Pull the image once from a simplestreams remote that the *management host* can reach:

```console
$ lxm image import images:ubuntu/24.04 --alias lab-ubuntu
Imported images:ubuntu/24.04 from https://images.linuxcontainers.org as local alias "lab-ubuntu"
Reference it offline as: image: local:lab-ubuntu
```

The default alias is `<remote>/<alias>` for containers (`images/ubuntu/24.04`) and adds `/vm` for virtual machines, which is the same canonical name a `remote:alias` fetch would have used — so a later switch to `local:` is a drop-in replacement.

!!! note
    `--remote-url` overrides the built-in remote URL, for a local simplestreams mirror:

    ```console
    $ lxm image import lab:ubuntu/24.04 --remote-url https://10.30.1.20/simplestreams --alias lab-ubuntu
    ```

    The provider itself does not need internet access for this: the image is pulled by the daemon from the URL your management host tells it, so use an address the provider can reach.

### 3. Reference the image locally

```yaml
schema: lxm/config/v2
name: app01
image: local:lab-ubuntu
status: present
```

`lxm plan` shows no image fetch for this reference, and `lxm apply` creates the container from the provider's own store:

```console
$ lxm plan .
Plan: 1 to create, 0 to update, 0 to recreate, 0 to delete, 0 noop across 1 manifest(s)
```

## Verify

Apply and list the fleet:

```console
$ lxm apply .
Applied 1 change(s) across 1 instance(s); 0 unchanged
$ lxm list
NAME   TYPE       STATUS   MANAGED  GROUPS  IMAGE              IP          PORTS  SOCKETS
app01  container  Running  true     -       local:lab-ubuntu   10.0.0.123  -      -
```

`MANAGED=true` and `IMAGE` showing the recorded `local:` reference prove the create used the local store, and a second `lxm apply` plans `0 to create` (idempotent).

## Build and retire golden images

Airgapped clusters often need an image that does not exist upstream: a base with your toolchain,
CA certificates, or a pinned runtime. `lxm image publish` turns a stopped instance into a
provider-local image on the same daemon and project that the next apply targets; `lxm image delete`
retires the image it replaces (issue #66). Both honour the invocation targeting flags, so add
`--remote prod --project fleet` when the daemon is remote.

### 1. Publish a configured instance

Configure the source instance as usual (`lxm apply`), then publish it. The image is published by
fingerprint first and aliases are written only after the publish succeeds, so a failed publish can
never delete or repoint a working golden-image alias:

```console
$ lxm image publish base-2404 \
    --alias golden/base-2404 \
    --description "24.04 toolchain" \
    --property os=Ubuntu --property release=24.04
Published instance "base-2404" as image b6e3af5e3047 (container/x86_64)
Alias "golden/base-2404" -> b6e3af5e3047 (created)
```

* A **running** instance is refused with exit `2` unless you pass `--stop` (graceful) or
  `--force-stop`; the instance is **left stopped** and the command warns about it. `--stop` and
  `--force-stop` are mutually exclusive.
* An existing alias is only repointed with `--replace-alias`; without it the command exits `2`
  *before* publishing and its message names the alias's current target.
* Re-publishing the same unchanged stopped instance **with the same flags** is normally idempotent:
  it reports the same fingerprint and `changed: false`. The fingerprint is content+metadata-derived,
  so provider-side metadata (and `--property`/`--description`/`--compression`) can yield a new
  fingerprint; `changed` is always computed from the observed result. Aliases never participate in
  the fingerprint,
  but the instance's properties (including `--description`) and `--compression` do — changing one
  of those can produce a new fingerprint.
* `--format json` puts the post-alias view in `images[]` and one
  `{action: "published", changed, ok, type}` item in `results[]`; a failed alias write after a
  successful publish exits `4` and reports the published fingerprint so you can clean up.
* `--dry-run` stops nothing, publishes nothing, and writes no alias.

### 2. Use the image and retire the old one

Reference the published image by alias or fingerprint — no fetch is attempted:

```yaml
schema: lxm/config/v2
name: app01
image: local:golden/base-2404
status: present
```

Preview the removal of the image it supersedes (the preview does **not** require `--force`):

```console
$ lxm image delete golden/base-2404 --dry-run
Dry-run: would delete image b6e3af5e3047 (container/x86_64); aliases removed with it: golden/base-2404
Warning: image still referenced by aliases: golden/base-2404 (--force would remove them with the image)
```

Then delete it for real:

```console
$ lxm image delete golden/base-2404 --force
Deleted image b6e3af5e3047 (container/x86_64)
Cascaded aliases: golden/base-2404
Warning: image still referenced by aliases: golden/base-2404 (removed with --force)
```

!!! warning

    An image that still has aliases, or that is the base image (`volatile.base_image`) of an
    existing instance, is only deleted with `--force`. The provider removes aliases together with
    the image, and existing instances keep running — but they can no longer be recreated or rebuilt
    from that image. lxm lists every affected alias and instance before it proceeds.

### 3. Verify what the cluster can run offline

```console
$ lxm image list
FINGERPRINT                                                       TYPE       ARCH    OS               ALIASES
b6e3af5e30475c8f4e2b2d5103fe7ccd879ecba5def86e69641ea104e7008fcf  container  x86_64  Ubuntu/24.04     golden/base-2404
```

The published fingerprint appears with the `golden/base-2404` alias; any instance created from
`image: local:golden/base-2404` needs no route to an image server.

## When things go wrong

| Symptom | Cause | Fix |
|---|---|---|
| `unknown image remote "local"` | The manifest declares `image_remotes: {local: …}`. `local` is reserved. | Remove the declaration; use `image: local:<ref>` for provider-local images. |
| `Failed getting image: The requested image couldn't be found` | A `remote:alias` reference on a disconnected provider, or a fingerprint/alias that is not in the store. | `lxm image list`; import the image (step 2) or use the fingerprint that already exists. |
| `image fetch is disabled (LXM_IMAGE_FETCH=0)` | Fetching is disabled and the reference is a remote form. | Switch the manifest to `local:` after seeding, or allow the fetch. |
| Plan always wants to recreate an adopted container | The manifest uses the launch reference, not the identity lxm reports. | Run `lxm list` and use the `IMAGE` value it reports (see [Authoring Manifests](author-manifests.md#10-adopt-existing-containers)). |
| `instance "x" is running; pass --stop to stop it gracefully or --force-stop …` (exit `2`) | `image publish` on a running instance | Re-run with `--stop`/`--force-stop`; the instance is left stopped. |
| `image alias "a" already exists (currently targeting …); pass --replace-alias …` (exit `2`) | Existing alias without `--replace-alias` | Add `--replace-alias`; nothing was published. |
| `--compression is not supported by this provider …` (exit `4`) | The daemon lacks the `image_compression_algorithm` extension | Omit `--compression`. |
| `refusing to delete image "…": still referenced by aliases: …` (exit `2`) | `image delete` without `--force` on an aliased/in-use image | Confirm the cascade, then `--force`; preview first with `--dry-run`. |

## Related

* [Image references and remotes](../reference/manifest.md#image)
* [CLI reference — `lxm image`](../reference/cli.md#lxm-image) — publish/delete flags and exit codes
* [Authoring Manifests](author-manifests.md) — adoption and inheritance rules
* `IMAGE-SPEC.md` in the repository — the authoritative contract for image resolution
