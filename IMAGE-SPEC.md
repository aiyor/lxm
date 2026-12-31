# IMAGE-SPEC — Cloud Image Lookup & Fetch (`image:` remote resolution)

**Feature**: `image: <remote>:<alias>` (the existing `#RemoteAlias` form) resolves and fetches a
cloud image from a simplestreams image server when the image is not already cached in the local LXD
image store, before creating or rebuilding an instance.

**Status**: IMPLEMENTED. The design (including the independent review resolution) lives in
`.scratch/image_design.md`; this spec is the authoritative, locked contract for the implementation.

**Schema**: `lxm/config/v2`. The canonical manifest-schema reference (the field tables) lives in
[`SPEC_MANIFEST.md`](SPEC_MANIFEST.md); keep the two in sync when either changes.

---

## 1. Overview & Goals

`lxm` treats every `image:` reference as a **local** LXD image identity. The plan engine copies
`manifest.Image` verbatim into the create payload (`api.InstanceSource{Alias: ...}`). If the
reference is not already present in the local LXD image store, `lxm apply` fails late with LXD's
`image not found`.

The manifest schema has always accepted the `remote:alias` form (`#RemoteAlias`), and the user guide
documents `image: ubuntu:22.04` as a valid reference — but nothing actually resolved the `remote:`
prefix. This feature makes `remote:alias` **meaningful**: when such a reference is not cached
locally, lxm looks the image up on the named remote (a simplestreams image server) and fetches it
into the local store before creating or rebuilding the instance.

1. Make `image: <remote>:<alias>` resolve and fetch from a cloud image server when the image is not
   already cached locally — with zero new fields required for the common case.
2. Preserve the exact current behaviour for **local** references: a bare alias (`#LocalAlias`) or a
   fingerprint (`#Fingerprint`) never triggers a remote fetch, and a miss fails exactly as it does
   today.
3. Let operators declare **custom remotes** and **override the built-in remotes** with a new
   fleet-scoped `image_remotes:` section, in the same style as `vswitches:` / `network_policy:`.
4. Preserve the plan-first contract: `lxm plan` is deterministic, offline with respect to the image
   remote, and surfaces the fetch as an explicit planned action; `lxm apply` executes it before any
   instance mutation.

### Non-Goals (v1)

- Fetching from LXD servers that require authentication or custom certificates (public simplestreams
  over HTTPS only).
- Per-instance architecture or variant selection (delegated to the LXD daemon's simplestreams
  resolver — host architecture, default variant — identical to `lxc image copy images:… local:`).
- Refreshing already-cached images. Once cached, lxm never re-fetches under the same reference.
- Property-based cache detection. The cache probe keys on a single deterministic alias name (§4.3).

---

## 2. Manifest Schema (`lxm/config/v2`)

### 2.1 `image:` (unchanged, semantics expanded)

| Form | CUE match | Behaviour |
| :-- | :-- | :-- |
| fingerprint | `#Fingerprint` | Local only. Never fetched. Miss fails as today (exit 4). |
| bare alias (no `:`) | `#LocalAlias` | Local only. Never fetched. Miss fails as today (exit 4). |
| `remote:alias` (one `:`) | `#RemoteAlias` | **Remote.** Fetched on miss (§4). |
| `local:<fingerprint|alias>` | `#ProviderLocalImageRef` | **Explicitly provider-local.** Never resolved through `image_remotes`, never fetched; the inner reference names an image already present in the managed provider's own store (§2.5, issue #21). |

`ubuntu/22.04` (slash, no colon) matches neither form and is rejected at authoring time (exit 3)
exactly as it is today. The colon form is the **only** remote form.

### 2.2 `image_remotes:` (new, fleet-scoped)

A fleet-scoped registry mapping a remote **name** to a simplestreams **URL**. Declared like
`vswitches:`/`network_policy:` — typically in `_base.yaml`, inherited via `include`, and unioned
across every loaded manifest. Built-in remotes (§4.1) form the base layer; a same-named declaration
**overrides** a built-in.

```yaml
schema: lxm/config/v2
image_remotes:
  ubuntu: https://cloud-images.ubuntu.com/releases   # overrides the built-in (e.g. to a mirror)
  corp-images: https://images.corp.example.com       # custom remote
```

| Field (key) | Type | Default | Rules |
| :-- | :-- | :-- | :-- |
| `<remote>` (map key) | string | — | `=~"^[a-zA-Z0-9_.-]+$"` (same charset as the remote part of `#RemoteAlias`). |
| `<url>` (map value) | string | — | An `http://` or `https://` URL with a non-empty host (Go-validated, §7.2). Scheme `https` is required in production; `http` is rejected unless the host is loopback. Stored and compared in **canonical form** (§2.3). |

Merge semantics (locked):

* **Within an include chain** (`MergeConfigs`): `image_remotes` is merged **key-wise**, overlay
  winning per key.
* **Across sibling manifests** (fleet union): the effective registry is the union of every loaded
  manifest's `image_remotes` plus the built-ins. Identical `(name, url)` duplicates are deduplicated
  silently; the **same name with a different canonical URL** across two loaded manifests fails with
  exit 3 citing both files (mirrors the `vswitches:` conflict rule).

### 2.3 URL canonicalization (locked)

URLs are **canonicalized** before storage and comparison:

1. `url.Parse`; reject unparsable URLs (exit 3).
2. Lowercase the **scheme** and **host**.
3. Trim trailing `/` from the path, and drop the path entirely when empty.
4. The canonical string is the normalized scheme+host+path (port preserved).

`ValidatePostMerge` (Go-side) and the fleet-union conflict check both operate on the canonical form,
so `https://cloud-images.ubuntu.com/releases` and `https://cloud-images.ubuntu.com/releases/` (and
`HTTPS://CLOUD-IMAGES.UBUNTU.COM/releases`) compare equal.

Locked deviations / edge notes (verified against the implementation):

* **Query strings are preserved** in the canonical form (`path?query`), so two URLs differing only by
  `?token=` never compare equal and hide a genuine conflict.
* **The port is preserved verbatim**, so `https://h:443/x` and `https://h/x` compare **unequal**
  (explicit default port vs omitted). This is intentional and conservative — a same-endpoint false
  conflict is safer than a different-endpoint false equality.

### 2.5 Provider-local references (`local:`) and seeding airgapped clusters

Issue #21: on a cluster with no route to the internet, every `remote:alias` fetch fails, and there
was no *named* way to say "use the image that is already in the provider's store". The bare
fingerprint form has always worked for that (it is a `#Fingerprint`, local-only by §7.1), but it is
not discoverable from the spec, and `remote:alias` reads like a provider-qualified reference when it
is in fact a simplestreams remote.

The explicit provider-local form is:

```yaml
image: local:afa7339f0b6f          # fingerprint in the provider's local store
image: local:lab-ubuntu-24.04      # local alias in the provider's local store
image: local:images/ubuntu/24.04   # any seeded alias, nested paths allowed
```

Semantics (locked):

* The `local:` prefix is **not** part of the image identity. The inner reference is used verbatim as
  `InstanceSource.Fingerprint` when it looks like a hex fingerprint, otherwise as
  `InstanceSource.Alias` (§5.1).
* A provider-local reference is **never** looked up in `image_remotes`, **never** planned as
  `ImageOp{fetch}`, and **never** fetched. A miss fails at apply with the daemon's not-found error
  (exit 4), exactly like a bare fingerprint.
* `local` is a **reserved remote name**: declaring `image_remotes: {local: https://…}` is rejected
  (exit 3), so the two meanings can never collide.
* The form is additive: bare fingerprints and bare aliases keep their existing meaning.

Seeding a store deliberately is the other half. Two commands are part of this feature:

```console
$ lxm image list
FINGERPRINT       TYPE       ARCH   OS            ALIASES
afa7339f0b6f      container  x86_64 Ubuntu/noble  lab-ubuntu

$ lxm image import images:ubuntu/24.04 --alias lab-ubuntu
Imported images:ubuntu/24.04 from https://images.linuxcontainers.org as local alias "lab-ubuntu"
Reference it offline as: image: local:lab-ubuntu
```

* `lxm image list` enumerates the managed provider's own image store (fingerprint, type,
  architecture, `os/release`, aliases). Every listed fingerprint or alias is directly usable as
  `image: local:<…>`.
* `lxm image import <remote:alias> [--alias <name>] [--type container|virtual-machine] [--remote-url <url>]`
  pulls once from a simplestreams remote into the provider's store. The remote name resolves against
  the built-in remotes (or `--remote-url`); the default local alias is `<remote>/<alias>` for
  containers and `<remote>/<alias>/vm` for VMs — the same canonical name a `remote:alias` fetch would
  have produced (§4.2), so a later switch to `local:` is a drop-in.
* The store is also writable from a configured instance and the resulting images are deletable:
  `lxm image publish` / `lxm image delete` (issue #66) — see §2.6 for the ordering, alias,
  property/compression, idempotence and cascade contracts.

The intended airgapped lifecycle is therefore: import on a connected host that can reach the
provider, then run every manifest with `local:` references. See
[`docs/howto/airgapped-images.md`](docs/howto/airgapped-images.md).

### 2.6 Publishing and deleting provider-local images (issue #66)

Seeding a store from a simplestreams remote covers airgapped clusters. Golden-image workflows also
need the other direction: turn a configured instance back into a provider-local image, and delete
the superseded image afterwards — on the same daemon/project the next `apply` targets, with
machine-readable output. Two commands do that:

```console
$ lxm --remote prod --project fleet image publish web-01 --alias golden/web
Published instance "web-01" as image d34b6f14d2b9 (container/x86_64)
Alias "golden/web" -> d34b6f14d2b9 (created)

$ lxm image delete golden/web --force    # aliased image: --force required
Deleted image d34b6f14d2b9 (container/x86_64)
Cascaded aliases: golden/web
```

`lxm image publish <instance> [flags]`:

| Flag | Description |
| :-- | :-- |
| `--alias <name>` | Alias to create or repoint; repeatable (`StringArrayVar`). Names may contain `/` (the canonical `remote/alias` form used by `image import`) but not `:` or control characters; empty and duplicate names are exit `2`. Aliases are written in sorted order. |
| `--replace-alias` | Repoint an existing alias to the published image. Without it, an existing alias is a usage error (exit `2`) detected **before** publishing; the previous target is named in the message. Requires at least one `--alias` (exit `2`). |
| `--description <text>` | Stored as the image property `description` (neither provider has an image description field). Also used as the alias description for a newly created alias, or for an explicitly repointed alias when the flag is given; without it a repointed alias keeps its previous description. Overrides `--property description=…`. |
| `--property key=value` | Image property; repeatable. A value may be empty; a missing `=` or empty key is exit `2`. Standard keys: `os`, `release`, `variant`. Properties are image metadata visible to image consumers — not a secret channel. |
| `--compression <algo>` | `none`, `gzip`, `xz` or `zstd` (trimmed/lowercased). Requires the provider's `image_compression_algorithm` extension (exit `4` when absent). Omitted ⇒ daemon default. |
| `--stop` | Gracefully stop a running instance before publishing. The instance is **left stopped** (a warning says so). |
| `--force-stop` | Force-stop a running instance before publishing; mutually exclusive with `--stop` (exit `2` when both are given). Also leaves the instance stopped. |
| `--dry-run` | Global flag. Preview only: no stop, no publish, no alias write. The alias preflight still lists existing aliases; nothing is mutated. |

`lxm image delete <fingerprint|prefix|alias> [flags]`:

| Flag | Description |
| :-- | :-- |
| `<ref>` | Full fingerprint, unique fingerprint prefix, or exact alias name (the alias target is resolved). An optional `local:` prefix is stripped. |
| `--force` | Global flag. Required when the image still has aliases, or is the base image (`volatile.base_image`, full fingerprint or unambiguous prefix) of an existing instance. Refusal is exit `2` and names every alias and instance that would be affected; with `--force` the command reports the alias cascade and instance usage. |
| `--dry-run` | Resolves and previews the deletion (including any alias cascade / instance usage) without deleting; `--force` is not required for a preview. |

**Safety ordering (locked).** Publishing is two provider operations, not one atomic operation:

1. `GetInstance`. A not-found instance is exit `5`; other lookup errors are classified by the
   provider (exit `4`).
2. Every flag is validated (exit `2`) before any mutation: alias names, `--stop`/`--force-stop`
   exclusivity, `--replace-alias` requires `--alias`, `--property` syntax, and the `--compression`
   allowlist + extension gate.
3. A running instance is refused unless `--stop`/`--force-stop` (exit `2`, actionable). The stop is
   performed, then the instance is re-read and must report `Stopped` (otherwise exit `4`,
   "refusing to publish"); the instance is left stopped.
4. Alias preflight over `GetImageAliases`: an existing alias without `--replace-alias` is exit `2`
   before the publish — no image is created, the old alias is untouched.
5. `--dry-run` returns here.
6. `PublishImage` is called **without aliases**. The fingerprint comes from the completed
   create-image operation's `Metadata["fingerprint"]`; the image is then read back to populate
   type/architecture/properties. A missing fingerprint, failed operation, or read-back failure is
   exit `4`.
7. Only then are aliases written, in sorted order, via a `GetImageAlias` →
   `CreateImageAlias`/ETag-checked `UpdateImageAlias`. An alias failure exits `4` with the
   **published fingerprint in the error and a warning** so callers can clean up — the image is
   never auto-deleted (it may be a pre-existing image another alias depends on).
8. `images[]` reports the post-alias view.

Ordering consequence: the stop (step 3) precedes the alias preflight (step 4), so a `--stop`
invocation that then hits an alias collision leaves the instance stopped even though the command
exits `2`. `--dry-run` performs neither the stop nor the publish.

**No `Aliases` in the publish request (deliberate).** Both SDKs expose `ImagesPost.Aliases`
(`image_create_aliases`), but the command does not use it. Keeping publication and alias writes as
two separately-failing operations is what makes the preflight guarantee enforceable (an existing
alias without `--replace-alias` aborts *before* the image exists), lets a repoint be a single
ETag-checked write that detects a concurrent operator instead of silently winning, gives one
uniform create/repoint path for both providers, and keeps failure attribution unambiguous: either
"the publish failed and no alias was touched" or "the image exists and alias N failed". The alias
step still cannot damage the previous golden image — it is a single server-side write.

**Fingerprint-from-operation-metadata.** `PublishImage` waits for the create-image operation and
reads `metadata["fingerprint"]` — the same contract the provider CLIs rely on (LXD even serialises
instance publishes under its `imagePublishLock`). There is no before/after image-list diff and no
guessed fingerprint: absence of the metadata key fails closed with exit `4`. The fingerprint is the
image identity; **aliases never participate in it**.

**Idempotence.** Re-publishing the same unchanged stopped instance with the same flags *normally*
yields the same fingerprint, and the command reports `changed: false` when the fingerprint already
existed before the invocation **and** no alias write actually changed a target/description. The
provider may also fold instance metadata (for example image creation data or volatile instance
attributes) into the image identity, so a re-publish can produce a new fingerprint even with
identical flags; `changed` is always computed from the fingerprint the daemon actually produced,
never from an assumption. When the daemon refuses to create an image that already exists, the
operation metadata still names the existing fingerprint and the publish is reported as the
idempotent success it is. `changed` is
`true` when the image is new, or when at least one alias was created/repointed/re-described. A
fingerprint is content+metadata-derived by the daemon: image `properties` are part of the image's
metadata (`ImageMetadata.properties`) and the compression algorithm changes the encoded archive, so
**changing `--property`/`--description`/`--compression` can publish a different fingerprint**
(`changed: true`) — only the alias set is guaranteed not to affect the fingerprint. The test fake
(the shipped oracle) derives its deterministic fingerprint from instance + properties + compression
for exactly that reason.

**Alias semantics.** An absent alias is created with the published image's type and the requested
description. An existing alias is repointed only under `--replace-alias`; the update is ETag-checked,
so a concurrent repoint surfaces as exit `4` rather than last-writer-wins. An existing alias keeps
its description unless `--description` is given. The post-alias `images[].aliases` view includes the
requested aliases plus any unrelated pre-existing alias that already targets the same fingerprint.

**Delete resolution.** Exact full fingerprint first, then a unique fingerprint prefix, then an
exact alias name (resolved to its target; an alias pointing at a missing image is exit `5`).
An ambiguous prefix is exit `2` and lists the candidates; an unknown reference is exit `5`.
The provider daemon has no "image in use" guard and cascades aliases with the image, so the CLI adds
the two gates: aliases ⇒ `--force`, instance base image ⇒ `--force`. Deletion never stops or breaks
a running instance, but a later recreate/rebuild that needs the image will fail. A failed instance
usage probe (listing instances) is a warning, not a gate.

Delete warnings (text `Warning:` lines and `warnings[]`):

* aliases on a forced delete — `image still referenced by aliases: <a, b> (removed with --force)`;
  on a dry run the suffix is `(--force would remove them with the image)`.
* instance base-image usage — `image is the base image of instances: <names>; they keep running,
  but recreate/rebuild will need the image again`.
* a failed usage probe — `could not check whether image <short> is the base image of an instance:
  <error>`.

**Targeting and scope.** Both commands honour `--provider/--remote/--project`; the publish/delete
happens on that daemon and project. `--target` is accepted like every global flag, but images live
in the daemon's store, not in a cluster member, so it does not change the operation. Project image
visibility follows the provider's project settings (e.g. LXD/Incus `features.images`), and a
published image exposes the instance's **entire root filesystem** as a persistent image — publish a
purpose-built instance deliberately. `--dry-run` never mutates.

**Exit codes.** `0` success/dry-run · `2` bad flags, running instance without a stop choice,
existing alias without `--replace-alias`, `--replace-alias` without `--alias`, unforced
aliased/in-use delete, ambiguous fingerprint prefix · `4` provider failure (publish/alias/delete,
missing fingerprint metadata, absent compression extension) · `5` publish instance or delete
reference not found. No new codes.

**JSON.** Both commands stay inside the single `lxm/result/v1` envelope: `results[]` carries one
item (`action` `published`/`would-publish`/`deleted`/`would-delete`, `changed`, `ok`), and
`images[]` carries the post-alias (publish) or deleted-with-cascade (delete) `ImageInfo`. A publish
dry run reports `images: []` (the fingerprint is unknown). See
[`SPEC_RESULT.md`](SPEC_RESULT.md) §"Additive Fields for Issues #66–#75".

**Verification.** Command-level behaviour is covered by `cmd/lxm/image_publish_test.go` against the
fake driver (publish-before-alias ordering, failed-publish alias preservation, alias-collision
preflight, description preservation on repoint, compression/property validation, running
refusal/stop paths, idempotent republish, alias-failure fingerprint reporting, dry-run, delete by
fingerprint/prefix/alias/`local:`, `--force` gates, ambiguous prefix, JSON shape). The live LXD
verification performed here was read-only/dry-run; a **live publish/delete mutation gate was not
run** in this environment. [`TESTING.md`](TESTING.md) tracks that pre-release gate.

---

## 3. Go Structs & Resolution Helpers (`internal/config`)

`Config.ImageRemotes map[string]string` (`yaml:"image_remotes,omitempty"`). No custom
`UnmarshalYAML`; `MergeConfigs` merges it key-wise (§2.2). Two pure helpers (deterministic, no I/O):

```go
// SplitImageRef returns (remote, alias, true) for the remote:alias form and
// ("", image, false) otherwise (fingerprint or bare alias).
func SplitImageRef(image string) (remote, alias string, isRemote bool)

// ImageLocalRef returns the local LXD image identity for the resolved instance
// type. For remote:alias it is the canonical TYPE-QUALIFIED local alias
// (§4.2); for fingerprint and bare alias it is the reference itself.
func ImageLocalRef(image, instanceType string) string
```

```go
var builtinImageRemotes = map[string]string{
    "ubuntu":       "https://cloud-images.ubuntu.com/releases",
    "ubuntu-daily": "https://cloud-images.ubuntu.com/daily",
    "images":       "https://images.lxd.canonical.com",
}
```

`CanonicalizeImageRemoteURL(name, raw)` validates + canonicalizes a URL (§2.3/§7.2).
`EffectiveImageRemotes(configs)` compiles the fleet registry (built-ins overlaid by declarations,
with conflict detection).

---

## 4. Image Reference Resolution & Identity (locked)

### 4.1 Remote name → URL resolution order

For `image: <remote>:<alias>`, the effective URL is resolved in this order:

1. `image_remotes[<remote>]` (fleet-scoped declaration),
2. `builtinImageRemotes[<remote>]`,
3. otherwise — **plan-time config error, exit 3**:
   `unknown image remote "<remote>" (referenced by image "<remote>:<alias>" of instance "<name>");
   declare it under image_remotes:`.

Resolution is deterministic and offline; it happens at **plan time** and the resulting URL is
materialized onto the planned fetch op (§5.4).

### 4.2 Canonical local alias (the idempotency key, TYPE-QUALIFIED)

A fetched `remote:alias` image is tagged in the local store with a deterministic alias name that
**encodes the instance type**, so a container image and a virtual-machine image for the same
`remote:alias` never collide:

```
container         ubuntu:22.04        →  ubuntu/22.04
                  images:ubuntu/22.04  →  images/ubuntu/22.04
                  ubuntu-daily:24.04   →  ubuntu-daily/24.04
virtual-machine   ubuntu:22.04         →  ubuntu/22.04/vm
                  images:debian/12     →  images/debian/12/vm
```

LXD image aliases are unique per project+name (`UNIQUE (project_id, name)`), and creating an image
whose alias already exists is rejected with `Alias already exists`. Baking the type into the name
(`/vm` suffix) removes the ambiguity entirely and makes the cache probe a plain name lookup (§4.3).
The alias is opaque to lxm — it is never parsed back into a reference.

`<remote>/<alias>[/vm]` is always a valid LXD local-alias name. This name is what lxm looks for in
the cache probe, what the fetch op creates, and what the create/rebuild payload uses as its
`Source.Alias` (§5.1).

### 4.3 Cache probe (local only, no network)

The reference is **cached** iff the canonical **type-qualified** local alias `ImageLocalRef(image,
instanceType)` exists in the local image store (probed via `ImageService.GetImageAliases`, §8). The
canonical alias is authoritative, deterministic, and greppable via `lxc image alias list`. Because
the type is encoded in the alias name, the probe key is the alias name alone.

Consequence (locked): an image the operator hand-copied **without** the canonical alias is treated
as a miss and re-fetched. This is safe — the fetch is idempotent (LXD adopts/refreshes the image and
re-tags the alias).

### 4.4 Type, architecture, variant (delegated)

The fetch is performed by the **LXD daemon** via a simplestreams pull (§8), so type is selected by
`source.image_type` (from the manifest's resolved `type`), architecture is the daemon's own, and
variant is the stream's default. v1 does **not** expose `image_arch:`/`image_variant:`.

### 4.5 Live-instance matching (recorded reference)

The existing `imageMatches` heuristic reconciles a reference against a live instance's recorded
`image.os`/`image.release`, but fails for every remote whose name is not the OS name (`images:debian/12`
parses `osPart = "images"` vs live `image.os = "debian"` → perpetual recreate). Fix (locked):

1. `buildInstancesPost` sets `post.Config["user.lxm.image"] = manifest.Image` (create **and**
   recreate, since both use `buildInstancesPost`).
2. `imageMatches` first returns `true` when `liveConfig["user.lxm.image"]` equals the desired
   reference (trimmed, case-insensitive), before any OS/release heuristic:

```go
func imageMatches(desired, live string, liveConfig map[string]string) bool {
    if desired == live { return true }
    if recorded := strings.ToLower(strings.TrimSpace(liveConfig["user.lxm.image"])); recorded != "" &&
        recorded == strings.ToLower(strings.TrimSpace(desired)) {
        return true
    }
    // ... existing fingerprint + os:release heuristics remain as fallback for
    // legacy instances created before user.lxm.image existed ...
}
```

The recorded value is not diffed (`computeDiffs` never diffs `user.lxm.*` keys), is preserved across
`update`, and is **kept authoritative on every path that changes the image identity**:

* **Create** (`buildInstancesPost`) records `manifest.Image`.
* **Recreate fallback** (delete+create) records it via the same create payload.
* **Rebuild** (non-fallback) re-records it: LXD's rebuild preserves `user.*` config but resets
  `image.*` to the new image (`lxd/instance/drivers/driver_common.go` `rebuildCommon`), and
  `InstanceRebuildPost` carries only `Source`. Without a refresh the record would stay stale and
  re-plan a perpetual, destructive recreate for non-OS remotes — and could even mask real drift (a
  stale record equal to a reverted manifest reference). The executor therefore issues a targeted
  config PUT after a successful rebuild (`refreshImageRecord`): it copies the live config
  (preserving the fresh `image.*` keys — an instance PUT is a full-replace, so a bare create-payload
  config would wipe them) and updates only `user.lxm.image`.
* **Update** (`buildInstancePut`) re-records `manifest.Image`, which also backfills legacy instances
  created before the key existed.

**Rebuild preserves `user.*` — recipes must be re-run explicitly.** Because LXD's rebuild keeps the
instance's `user.*` config keys, the record is not the only state that survives: the recipe
idempotency digests (`user.lxm.recipe.<id>.hash`) and order key survive too, while the root
filesystem does not. A rebuild therefore **must** re-run every declared recipe regardless of the
preserved digests; the planner marks every recipe `run_recipe`/`recreate` and apply executes them
(`SPEC_MANIFEST.md` §3.16, `internal/plan` `recipeModeRecreate`). `--force` is not needed for this
re-run — it is only the gate for destructive snapshot purging when snapshots exist
(`rebuild requires --force gate when instance snapshots exist`). Relying on the stored digests after
a rebuild would silently leave the new root filesystem un-provisioned.

---

### 4.6 Adoption and derived image identity (issue #33 finding 3)

A container launched outside lxm (e.g. by `incus launch`) has no `user.lxm.image` record, so lxm
cannot know the reference string it was created from. For those instances, image identity is
**derived** from the image properties the daemon recorded:

```
user.lxm.image            (lxm-created instances: authoritative, §4.5)
  └─ image.os + ":" + image.release   (adopted instances: derived identity)
       └─ volatile.base_image          (last resort: fingerprint)
```

Consequences for adoption, now documented:

* `lxm list` reports this same identity (preferring `user.lxm.image`, then `os:release`, then the
  base-image fingerprint), so the value to put in an adoption manifest is exactly the string
  `lxm list` shows.
* A manifest that instead uses the *original remote reference* (e.g. `images:ubuntu/24.04` for an
  instance launched from `images:ubuntu/24.04` that has no alias) plans a spurious `recreate`. Use
  the reported identity, or adopt via the launch reference only if it resolves to the same image.
* `user:` is presence-aware for the same reason (issue #33 finding 1): a manifest that omits `user:`
  keeps the live instance's value instead of forcing the `ubuntu` default onto an adopted
  container. The default user is only used when *creating* a new instance. See
  [`SPEC_MANIFEST.md`](SPEC_MANIFEST.md) §3.1.
* An adopted instance created by a tool that records `image.os`/`image.release` under different
  casing is compared case-insensitively (§4.5), so `Ubuntu:noble` and `ubuntu:noble` do not cause
  drift.

---


## 5. Reconciliation (`internal/plan`)

### 5.1 Resolved source in create/rebuild payloads

`buildInstancesPost` and the recreate `RebuildPost` use `config.ImageLocalRef(manifest.Image,
manifest.Type)` and map to the `api.InstanceSource` fields **explicitly**:

| `image` form | `Source.Fingerprint` | `Source.Alias` |
| :-- | :-- | :-- |
| fingerprint (12–64 hex) | `manifest.Image` | `""` |
| bare alias (`#LocalAlias`) | `""` | `manifest.Image` |
| `remote:alias` (`#RemoteAlias`) | `""` | `ImageLocalRef(image, type)` = `<remote>/<alias>[/vm]` (§4.2) |

Apply to: `buildInstancesPost` (create payload), `RebuildPost` (rebuild source), and the recreate
`InstancesPost`. This fixes the latent bug where a fingerprint manifest reference produced
`Alias: "<hex>"` and failed with `Image alias not found`. Additionally, `buildInstancesPost` records
`post.Config["user.lxm.image"] = manifest.Image` (§4.5).

This rewrite is deterministic and offline, and is what makes a post-fetch create succeed.

### 5.2 Reconciler signature

`Compute(manifest, live, volumes, imageAliases map[string]bool, imageRemotes map[string]string,
hasRebuildExt bool)`. `imageAliases` is the live local-alias inventory (a set of alias **names**
from `ImageService.GetImageAliases`, §8) and `imageRemotes` the effective registry compiled by the
command layer (built-ins ∪ declared union). Both keep `Compute` a pure, offline function; either may
be empty/nil for tests and non-image flows.

### 5.3 Fetch decision (in `Compute`)

For a `status: present` manifest (create and recreate paths only — not update/absent):

1. If `image` is **not** `remote:alias` → no image op (behaviour unchanged).
2. Resolve `remote` → URL against `imageRemotes`. Unknown remote → exit-3 error (§4.1).
3. Probe `imageAliases[config.ImageLocalRef(image, manifest.Type)]`. Present → no image op.
4. Absent → append an `ImageOp{fetch}` to the step (§5.4).

The plan never contacts the remote; the fetch op carries everything apply needs (including the
already-resolved URL).

### 5.4 Plan model: `ImageOp` + `Step.ImageOps`

```go
type ImageOp struct {
    Op         string `json:"op"`            // "fetch"
    Remote     string `json:"remote"`        // remote name (diagnostics)
    RemoteURL  string `json:"remote_url"`    // resolved simplestreams URL
    Alias      string `json:"alias"`         // alias on the remote
    LocalAlias string `json:"local_alias"`   // canonical TYPE-QUALIFIED local alias (§4.2)
    Type       string `json:"type"`          // "container" | "virtual-machine"
}

type Step struct {
    // ...
    ImageOps []ImageOp `json:"image_ops,omitempty"`
}
```

The image diff for a remote reference shows in the plan as it does today; the fetch is an additional
structured `image_ops` entry on the step, so `--format json` consumers see the exact fetch.

### 5.5 Diff rules (create/recreate only)

| Change | FieldDiff | ImageOp |
| :-- | :-- | :-- |
| new instance, `image` remote & uncached | `image` (old `∅`) | `fetch` |
| new instance, `image` remote & cached | `image` (old `∅`) | — |
| new instance, `image` local | `image` (old `∅`) | — |
| `image` change to uncached remote (recreate) | `image` (old→new, `RequiresRecreate`) | `fetch` |
| `image` change to cached remote / local (recreate) | `image` (old→new, `RequiresRecreate`) | — |
| `image` unchanged, `update`/`noop` | — | — |

Recreate with `RebuildFallback = true` follows the same rule: the fetch op is attached to the step
and runs before the delete+create.

---

## 6. CUE Schema Deltas (`internal/config/schemas/v2.cue`)

```cue
#ImageRemoteName: =~"^[a-zA-Z0-9_\\.\\-]+$"
#ImageRemoteNameInvalid: !~"^[a-zA-Z0-9_\\.\\-]+$"
```

Declared in `#LXM_AUTHORING` (as `image_remotes?: {[#ImageRemoteName]: string}`) and enforced in
`#LXM_RESOLVED`:

```cue
image_remotes?: {
	[#ImageRemoteName]: string
	[#ImageRemoteNameInvalid]: _|_
}
```

The positive key-pattern `{[#ImageRemoteName]: string}` alone is **not enforced** when the map is
nested inside `close({...})` — a CUE quirk (the same one that affects `vars`/`#EnvKey`, which is left
unchanged by this feature). Pairing it with the `[#ImageRemoteNameInvalid]: _|_` rejection (any key
that does not fully match the charset becomes `_|_`) makes the rule concrete in the resolved form.
`#LXM_AUTHORING` keeps the positive pattern as a tooling declaration; the authoring path relies on Go
for the diagnostic (below).

**Diagnostics (compensating control).** CUE's `_|_` error does not name the offending key (verified
with `cue.All()`), so the actionable message comes from Go: `validateImageRemoteNames` checks every
`image_remotes` key against `imageRemoteNameRe` and reports
`image_remotes: invalid remote name "<name>" (allowed characters: [a-zA-Z0-9_.-])`. It runs on every
production validation path:

| Path | Enforcement | Message |
| :-- | :-- | :-- |
| `lxm apply` / `plan` / `diff` (v2) | CUE `#LXM_RESOLVED` (`_|_`) + Go `ValidatePostMerge` | precise (Go fires first) |
| no-schema (v1-compat) manifests | Go `ValidatePostMerge` (CUE is skipped) | precise (Go is the sole enforcement) |
| `lxm compile` | CUE `#LXM_RESOLVED` + Go `MigrateManifest` | precise (Go runs before the CUE fallback) |
| external consumers of the resolved schema | CUE `#LXM_RESOLVED` (`_|_`) | generic CUE (contract/backstop) |

This is the "coarse CUE gate + Go rich validation" convention (mirroring `vswitch` `ipv4`). The URL
remains a bare `string` in CUE; rich URL validation (scheme, host, loopback-http rule) also runs
Go-side in `ValidatePostMerge`. `#ImageRef` is unchanged — the remote form is already accepted.

---

## 7. Locked Behavioral Rules

### 7.1 Local references never fetch
`#Fingerprint`, `#LocalAlias` and `#ProviderLocalImageRef` (`local:…`) references are local-only,
always. A miss fails at apply with LXD's `image not found` → exit 4 (unchanged). The `local:`
prefix is stripped before building the instance source, and `local` is a reserved `image_remotes`
name.

### 7.2 URL validation & canonicalization (`ValidatePostMerge`, exit 3)
Each `image_remotes` value must parse via `url.Parse` with scheme `https` (or `http` only when the
host is loopback — `localhost`/`127.0.0.0/8`/`::1`), and a non-empty host. It is then canonicalized
per §2.3 and stored/compared in canonical form. Violation:
`image_remotes["<name>"]: invalid image remote URL "<url>"`.

### 7.3 Unknown remote (plan time, exit 3)
`unknown image remote "<remote>" (referenced by image "<remote>:<alias>" of instance "<name>");
declare it under image_remotes:` (§4.1).

### 7.4 Remote-resolution / fetch failure (apply time, exit 4)
Any failure resolving the alias on the remote, pulling the image, or tagging the alias surfaces as
`PROVIDER_ERROR` (exit 4), retryable for transient network/connection errors. In addition to the errors
`ClassifyLXDError` marks retryable (ETag/412 conflicts), a fetch that times out
(`waitOpContext` deadline) is explicitly flagged retryable.

### 7.5 Global opt-out (`LXM_IMAGE_FETCH`)
The environment variable `LXM_IMAGE_FETCH` (default `"1"`) disables remote fetch when set to
`"0"`/`"false"`. When disabled, a `remote:alias` reference that is not cached is a **plan-time
config error (exit 3)**:
`image fetch is disabled (LXM_IMAGE_FETCH=0) but image "<remote>:<alias>" of instance "<name>" is
not cached locally`.

### 7.6 Never delete fetched images
The fetch/cache lifecycle never deletes images or aliases: `plan`/`apply` only add them, and a
fetched image persists for reuse. Deletion is only ever the explicit, gated
`lxm image delete <ref> --force` verb (issue #66, §2.6) — it is never invoked implicitly by a plan,
an apply, or a failed publish (a published-but-unaliased image is reported and left in place).

### 7.7 Idempotency & concurrency
Fetch is idempotent. LXD's `CreateImage` pull adopts an existing identical image rather than
duplicating it; the executor treats `Alias already exists: <name>` from `CopyRemoteImage` as a
**success/no-op** (a concurrent apply already fetched and tagged the image), so Phase −1 converges
under parallel `--jobs`. All other errors abort the phase (exit 4, §9).

### 7.8 `status: absent` and base manifests
`status: absent` manifests need no `image` (unchanged) and never produce image ops. Base manifests
may not declare `image` (unchanged) but **may** declare `image_remotes` (a shared registry is a
legitimate base concern).

---

## 8. Provider Service Extensions (`internal/provider`)

`ImageService` is provider-agnostic (defined in `internal/provider/driver.go` and implemented by the
LXD, Incus and fake drivers), mirroring `NetworkService`/`StorageService`:

```go
type ImageService interface {
    GetImages(ctx context.Context) ([]Image, error)
    GetImageAliases(ctx context.Context) ([]ImageAlias, error)
    CopyRemoteImage(ctx context.Context, remoteURL, alias, imageType, localAlias string) error
    // PublishImage turns a stopped instance into a local image. Aliases are
    // deliberately not part of the request (IMAGE-SPEC §2.6): they are written
    // only after the publish succeeds so a failed publish can never touch the
    // previous golden-image alias.
    PublishImage(ctx context.Context, req ImagePublishRequest) (*Image, error)
    // SetImageAlias creates an alias or repoints an existing one; a duplicate
    // name without Replace returns ErrImageAliasExists. The bool reports
    // whether anything changed.
    SetImageAlias(ctx context.Context, req ImageAliasRequest) (ImageAlias, bool, error)
    // DeleteImage deletes a local image by full fingerprint; the daemon
    // cascades aliases, which the command layer reports.
    DeleteImage(ctx context.Context, fingerprint string) error
}
```

`PublishImage` builds `ImagesPost{Source: {Type: "instance", Name: …}, Properties,
CompressionAlgorithm}` and passes a nil `ImageCreateArgs` (the non-nil upload form requires a
metadata file), waits the create-image operation, extracts `Metadata["fingerprint"]`, then reads the
image back with `GetImage` to populate type/architecture/properties. `SetImageAlias` is a
`GetImageAlias` → `CreateImageAlias` on 404 / `ErrImageAliasExists` when present without
`Replace` / ETag-checked `UpdateImageAlias` otherwise; it returns `changed: false` when the target
**and** description already match. `DeleteImage` waits the delete operation. A failed publish
operation is reported as-is (the fingerprint is only read from a completed operation), the command
never passes aliases in the publish request, and it never auto-deletes an image on a publish or
alias failure (§2.6).

`CopyRemoteImage` builds a simplestreams pull and awaits it (unchanged):

```go
op, err := s.client.CreateImage(api.ImagesPost{
    Source: &api.ImagesPostSource{
        ImageSource: api.ImageSource{
            Protocol:  "simplestreams",
            Server:    remoteURL,
            Alias:     alias,
            ImageType: imageType, // "container" | "virtual-machine"
        },
        Mode: "pull",
        Type: api.SourceTypeImage,
    },
    Aliases: []api.ImageAlias{{Name: localAlias}},
}, nil)
if err != nil { return err }
return waitOpContext(ctx, op)
```

The daemon performs the simplestreams download, arch/variant selection, and alias creation — the
same mechanism as `lxc image copy`. No client-side `ConnectSimpleStreams` is required in v1.

The fake driver implements the whole interface with an in-memory image store and alias set.
`CopyRemoteImage` records the request and seeds the canonical alias (so idempotency tests assert a
second apply no-ops); a duplicate alias returns LXD's real `Alias already exists: <name>` error,
which the executor tolerates (§7.7).

`ImageService` is embedded in `provider.Driver`, so `apply.Services` (= `provider.Driver`, §9)
exposes it. The plan/apply path builds the local-alias inventory from `GetImageAliases`
(`fetchImageAliases`). With a provider connection a failed inventory probe is **fail-closed**
(exit 4, like `fetchLiveSnapshots`): an empty inventory would plan a redundant simplestreams pull
for every cached remote image. Only an explicit `--offline` preview degrades to an empty inventory.

**Provider file surfaces (issue #67, same plumbing wave).** `InstanceService` gained the write/read
pair used by `lxm file push|pull` (so file transfer never shells out to `incus`/`lxc`):

```go
// InstanceService
WriteInstanceFile(ctx context.Context, name, path string, content io.Reader,
    opts InstanceFileWriteOptions) error
ReadInstanceFile(ctx context.Context, name, path string) (io.ReadCloser, FileInfo, error)
```

`WriteInstanceFile` can create a file, directory or symlink and carries explicit mode/uid/gid plus
the provider-capability `ModifyExisting` request; `ReadInstanceFile` returns the provider-reported
`FileInfo{Mode, UID, GID, Type}` (`"file"`/`"directory"`/`"symlink"`). `CreateInstanceFile` remains
the file-only wrapper used by recipes and apply. The image commands do not use these methods; they
are listed here because the #66/#67 provider-interface wave introduced them together.

---

## 9. Execution (`internal/apply`)

1. **Phase −1: image fetch.** Before Phase 0 (volume ops) and every instance step, the executor runs
   all `step.ImageOps` (deduplicated by `RemoteURL + Alias + Type` so a shared base image is fetched
   once across a fleet). A fetch failure aborts the apply with exit 4 (phase-abort semantics,
   matching the storage and network phases); `Alias already exists` is treated as success (§7.7).
   **Dry-run skips Phase −1 entirely** (no network, no mutation).
2. **Executor wiring.** `apply.Services` gains `lxd.ImageService`, and `defaultExecutor` gains an
   `imageSvc lxd.ImageService` field populated in `NewExecutor(svc Services)` alongside the existing
   `lxdSvc`/`netSvc`/`storageSvc`. `executeImageOp` calls `imageSvc.CopyRemoteImage` with the op's
   fields and classifies the error via `ClassifyLXDError`.
3. **Create/recreate ordering is already satisfied** by the payload rewrite (§5.1): the instance
   step's `Source.Alias`/`Source.Fingerprint` is the canonical local reference, which Phase −1
   guaranteed exists.

### Phase ordering (final)

| Phase | Step type | Guards |
| :-- | :-- | :-- |
| −1 | image fetch (`ImageOps`) | dry-run skip; phase-abort on failure (exit 4) |
| 0 | volume ops (`VolumeOps`) | unchanged (STORAGE-SPEC §10) |
| 1 | network steps | unchanged |
| 2 | instance steps | unchanged |

---

## 10. Result Envelope & Exit Codes

* **Plan/diff output**: fetch is a structured `image_ops` entry on the step (plus the usual `image`
  FieldDiff). No envelope change.
* **`lxm image publish`** (issue #66): `images[]` is the post-alias `ImageInfo` for the published
  fingerprint (requested aliases plus any unrelated alias already targeting it, `os`/`release` from
  the image properties); `results[]` carries one
  `{container: <instance>, type, action: "published", changed, ok: true}` item. `changed` is `false`
  only when the fingerprint already existed before the invocation and no alias target/description
  changed. A stop performed by the command adds the warning
  `instance "<x>" was stopped to publish and is left stopped`; a repoint adds
  `alias "<a>" repointed from <old> to <new>`. When the publish succeeds but an alias write fails,
  the envelope is exit `4` and still reports `images[]` with the published fingerprint plus a
  `warnings[]` entry so callers can clean up (the image is never auto-deleted). `--dry-run` uses
  `action: "would-publish"` with `images: []` (the fingerprint is unknown).
* **`lxm image delete`** (issue #66): `images[]` reports the deleted image with the aliases the
  daemon cascaded with it; `results[]` carries
  `{container: <ref>, action: "deleted", changed: true, ok: true}`. Forced alias cascades and
  instance base-image usage add warnings (see §2.6 for the exact texts); a failed instance-usage
  probe adds an advisory warning instead of aborting. `--dry-run` uses `action: "would-delete"`,
  reports the resolved image, and never mutates.
* **Exit codes**:
  * unknown remote / invalid URL / conflicting `image_remotes` / fetch-disabled miss ⇒ **3**
    (`CONFIG_ERROR`).
  * remote alias missing, no `<type>` image, network failure, LXD pull error ⇒ **4** (`PROVIDER_ERROR`);
    transient network errors are marked retryable.
  * local-alias/fingerprint miss at create ⇒ **4** (unchanged LXD error).
  * `image publish`/`image delete`: usage errors (including an existing alias without
    `--replace-alias`, a running instance without `--stop`/`--force-stop`, an unforced
    aliased/in-use delete, and an ambiguous fingerprint prefix) ⇒ **2**; publish/alias/delete
    provider failures (including a missing operation-metadata fingerprint and an absent compression
    extension) ⇒ **4**; a missing publish instance or delete reference ⇒ **5**. The JSON error
    envelope for these commands reports `retryable: false` (the ETag-conflict text is preserved in
    the message, but image commands do not propagate the executor's retryable flag).
  * No new exit codes.
