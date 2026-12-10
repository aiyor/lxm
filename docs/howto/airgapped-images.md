# Run lxm on an airgapped cluster

This guide shows you how to launch containers and VMs on a provider that has no route to the internet. lxm reads every `image:` reference as a local image identity and only fetches when you use a `remote:alias` form — so on a disconnected cluster you seed the provider's image store once and reference those images with `local:`.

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

## When things go wrong

| Symptom | Cause | Fix |
|---|---|---|
| `unknown image remote "local"` | The manifest declares `image_remotes: {local: …}`. `local` is reserved. | Remove the declaration; use `image: local:<ref>` for provider-local images. |
| `Failed getting image: The requested image couldn't be found` | A `remote:alias` reference on a disconnected provider, or a fingerprint/alias that is not in the store. | `lxm image list`; import the image (step 2) or use the fingerprint that already exists. |
| `image fetch is disabled (LXM_IMAGE_FETCH=0)` | Fetching is disabled and the reference is a remote form. | Switch the manifest to `local:` after seeding, or allow the fetch. |
| Plan always wants to recreate an adopted container | The manifest uses the launch reference, not the identity lxm reports. | Run `lxm list` and use the `IMAGE` value it reports (see [Authoring Manifests](author-manifests.md#10-adopt-existing-containers)). |

## Related

* [Image references and remotes](../reference/manifest.md#image)
* [Authoring Manifests](author-manifests.md) — adoption and inheritance rules
* `IMAGE-SPEC.md` in the repository — the authoritative contract for image resolution
