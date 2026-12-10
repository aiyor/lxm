# Provisioning with Recipes

This guide shows you how to run provisioning scripts inside an instance during `apply` — with
plan-visible drift, per-recipe content-hash idempotency, snapshot-before-recipe safety, and the
explicit escape hatches (`rerun: always`, `--force`).

## Prerequisites

* lxm installed ([Installation](../getting-started/installation.md))
* A working LXD or Incus host
* [Authoring Manifests](author-manifests.md) and the [Manifest Reference](../reference/manifest.md#recipes) recipes section

## 1. Declare recipes in the manifest

Recipes are groups of scripts, each with an optional `run_as` user (default `root`) and an optional
`rerun` policy (default `on_change`):

```yaml
# config/dev.yaml
schema: lxm/config/v2
include:
  - ../_base.yaml
name: recipe-demo
status: present
image: ubuntu:22.04
groups: [demo]
recipes:
  - run_as: root
    scripts:
      - recipes/hello.sh
  - run_as: dev
    scripts:
      - recipes/user-setup.sh
  - rerun: always                 # imperative script: run on every apply
    scripts:
      - recipes/reconcile.sh
```

Script paths resolve relative to the **manifest's directory** (`config/` in this example), so
`recipes/hello.sh` means `config/recipes/hello.sh`. Keep your scripts next to the manifests, like the
repository's own [`docs/examples/recipes/user-setup.sh`](../examples/recipes/user-setup.sh).

Script shorthands are also accepted: a bare path (`- recipes/hello.sh`) means run as `root`, and
`root:` groups the same way. All normalize to the object form.

A minimal script looks like this:

```bash
#!/bin/bash
# config/recipes/hello.sh
set -euo pipefail
echo "hello from recipe"
```

## 2. Preview the recipe work before apply

`lxm plan` computes each recipe's digest from the script files and compares it with the digest stored
on the live instance, so recipe drift is visible before anything runs:

```text
$ lxm plan config/dev.yaml
Plan: 1 to create, 0 to update, 0 to recreate, 0 to delete, 0 noop across 1 manifest(s)
Recipes: 3 to run, 0 unchanged
  run_recipe hello on recipe-demo (create)
  run_recipe user-setup on recipe-demo (create)
  run_recipe reconcile on recipe-demo (create)
```

The `Recipes:` section appears whenever any instance declares (or forgets) a recipe. `run_recipe`
and `reorder_recipes` mean "will execute"; `noop_recipe` means "digest matches — skipped".
Recipe-only drift does **not** change the instance's own plan action (a changed script must not look
like a config rewrite), so gate CI on the recipe section or on `plan.summary_details.recipes_to_run`:

```bash
lxm plan config/dev.yaml --format json \
  | jq -e '.plan.summary_details.recipes_to_run // 0 > 0'
```

## 3. Apply — lxm runs the changed recipes

On the first `apply`, lxm creates the instance, waits for readiness, runs each recipe, and records a
digest for each one (`user.lxm.recipe.<id>.hash`, current value `v2:<hex>`):

```text
$ lxm apply config/dev.yaml
Applied 1 change(s) across 1 instance(s); 0 unchanged; 3 recipe(s) run
```

Idempotency is **per recipe**: on later applies a recipe whose digest matches is skipped, and only
the recipes whose script bytes, effective run-as, `sudo`/`snapshot`/`retries`, or `env` changed run.
The next `plan` shows the converged state (a `rerun: always` group stays `to run` by design):

```text
$ lxm plan config/dev.yaml
Plan: 0 to create, 0 to update, 0 to recreate, 0 to delete, 1 noop across 1 manifest(s)
Recipes: 1 to run, 2 unchanged
  run_recipe reconcile on recipe-demo (rerun: always)
```

Before the first recipe that actually runs, lxm takes **one** snapshot named
`user.lxm.snap.<instance>-<timestamp>`, so a failed provisioning step has a one-command undo:

```text
$ lxm snapshot list recipe-demo
SNAPSHOT                                       STATEFUL  CREATED
user.lxm.snap.recipe-demo-1786234954443424477  false     2026-08-09T00:22:34Z
```

No snapshot is taken when every running recipe has `snapshot: false`, or when nothing executes (for
example an apply where every recipe's digest already matches).

## 4. How preview and verify recipe drift

### Preview: change one script

Edit a script and plan again. The change is shown with the old and new digest (shortened to eight
hex characters):

```text
$ lxm plan config/dev.yaml
Plan: 0 to create, 0 to update, 0 to recreate, 0 to delete, 1 noop across 1 manifest(s)
Recipes: 2 to run, 1 unchanged
  run_recipe hello on recipe-demo (changed 5c4874b9→9c191eb6)
  run_recipe reconcile on recipe-demo (rerun: always)
```

`lxm diff` prints the same section even when the instance action is `noop`, which is the fastest way
to inspect one instance:

```text
$ lxm diff config/dev.yaml recipe-demo
Diff for instance recipe-demo (action: noop, changed: false):
Recipes: 2 to run, 1 unchanged
  run_recipe hello on recipe-demo (changed 5c4874b9→9c191eb6)
  run_recipe reconcile on recipe-demo (rerun: always)
```

### Verify: what actually ran

`lxm apply` reports the recipe count on its headline, and `--format json` names the recipes that ran:

```bash
lxm apply config/dev.yaml --format json \
  | jq -r '.results[] | select((.recipes_run // []) | length > 0) | "\(.container): \(.recipes_run | join(", "))"'
```

`lxm status` shows the stored digests (and `--format json` reports `recipes_skipped` on an apply
that only skipped unchanged recipes):

```text
$ lxm status recipe-demo
Instance:      recipe-demo
Type:          container
Status:        Running (Code 103)
Architecture:  x86_64
IP Address:    10.171.13.22
Managed:       true
Groups:        demo

Recipe Hash Trail:
  - recipes_hello_sh: v2:5c4874b98da3f4c77f9886f3022a234c1ee43f639193684347624971fadb0e96
  - recipes_reconcile_sh: v2:e22c5e9c4bab73831f0010edbcb47ae2326a67e922d0973998f4fcb4a8502db1
  - recipes_user_setup_sh: v2:2a7311c4cbffdcb394b8f3121e8a07683bce48c6233a1e908629a8495b76bbed
```

### Preview: `--force` and recreate

`lxm plan --force` previews exactly what `apply --force` will execute — every declared recipe as
`run_recipe ... (force)`:

```text
$ lxm plan config/dev.yaml --force
Plan: 0 to create, 0 to update, 0 to recreate, 0 to delete, 1 noop across 1 manifest(s)
Recipes: 3 to run, 0 unchanged
  run_recipe hello on recipe-demo (force)
  run_recipe user-setup on recipe-demo (force)
  run_recipe reconcile on recipe-demo (force)
```

A recreate (for example after an `image:` change) **re-runs every declared recipe** even when the
stored digests still match: the rebuild preserves `user.*` but replaces the instance's root
filesystem, so the old digests would otherwise claim the new filesystem was already provisioned.
This re-run does not need `--force`.

### Retry after a failed recipe

When a recipe fails, apply exits `6` and **clears only the digests of the recipes that did not
complete**; recipes that finished keep their new digests. The next `plan` therefore retries exactly
the failed recipe, reported as `reason: new` (the plan has no digest baseline to compare, so it
cannot claim `changed`):

```text
$ lxm apply config/dev.yaml
Error: instance "recipe-demo" already existed and was not changed; the post-create step then failed: recipe script "recipes/hello.sh" failed with exit code 7 after 1 attempt(s). Nothing was rolled back; re-running apply is safe (the object is idempotent)
$ echo $?
6
$ lxm plan config/dev.yaml
Plan: 0 to create, 0 to update, 0 to recreate, 0 to delete, 1 noop across 1 manifest(s)
Recipes: 2 to run, 1 unchanged
  run_recipe hello on recipe-demo (new)
  run_recipe reconcile on recipe-demo (new)
```

The failed recipe and every selected recipe that never got to run lose their digests; recipes that
finished keep theirs (the unchanged `user-setup` above). Note the `(new)` reason also applies to a
`rerun: always` recipe whose digest was cleared — the plan has no baseline and must not claim a
content change. After fixing the script, `lxm apply` runs exactly those recipes. This also applies
when a recipe run is interrupted (Ctrl-C): the interrupted selection is cleared and retried, never
silently skipped. The same clearing happens to recipes deferred on a stopped or newly rebuilt guest,
so the next apply runs them.

## 5. Re-running: `--force`, `rerun: always`, and the recreate guard

Three different things can make a recipe run again:

* **Changed inputs** — the script content, effective run-as, or execution parameters changed. This
  re-runs only the affected recipe.
* **`rerun: always`** — a per-group opt-out of digest idempotency. The recipe runs on every apply
  and is shown as `(rerun: always)` in the plan. Use it only for scripts that are safe (or necessary)
  to run every time.
* **`--force`** — the global escape hatch: re-runs every declared recipe regardless of stored
  digests (plan preview: `(force)`), **and** it is also the gate that permits a destructive
  recreate/rebuild when the instance has snapshots.

!!! warning

    `--force` re-executes every recipe and (when snapshots exist) accepts a rebuild that permanently
    destroys them. Provisioning scripts are not always safe to run twice — installers, user creation,
    and config writes can fail or duplicate state on re-run. Prefer changing the script (which
    re-runs just that recipe) or using `rerun: always` on the one imperative recipe that needs it.

There is a second, related guard you will meet when the instance's **image** genuinely changes (you
edit `image:` in the manifest): a recreate destroys snapshots, and lxm refuses to destroy them
without `--force`:

```text
$ lxm apply config/dev.yaml
Error: rebuild: WARNING — all instance snapshots will be permanently destroyed (requires --force)
```

!!! warning

    Accepting a recreate with `--force` **permanently destroys the instance's snapshots**, including
    the `user.lxm.snap.*` pre-recipe snapshots. If you might need to roll back, take a manual
    snapshot first (`lxm snapshot create <name> before-rebuild`) and confirm your changes are
    committed to the manifest.

!!! note

    **Image identity matching.** lxm compares the manifest `image` against the identity LXD/Incus
    recorded at creation (`image.os`/`image.release`, the resolved fingerprint, and the
    version/description properties). An alias like `ubuntu:22.04` matches an instance created from
    it even though the daemon reports the release codename (`ubuntu:jammy`), so re-applying an
    unchanged manifest is a no-op. Only a real image change plans a recreate.

## 6. Reordering and removal

Real plan output for the three cases (`recipe-demo`; the fleet has `hello`, `user-setup`, and a
`rerun: always` `reconcile` recipe):

```text
# 1. Reorder existing recipes: every declared recipe re-runs, in the new order.
$ lxm plan config/dev.yaml
Plan: 0 to create, 0 to update, 0 to recreate, 0 to delete, 1 noop across 1 manifest(s)
Recipes: 3 to run, 0 unchanged
  reorder_recipes user-setup on recipe-demo (order)
  reorder_recipes hello on recipe-demo (order)
  reorder_recipes reconcile on recipe-demo (order)

# 2. Add a recipe at the front (order already settled): only the new recipe runs.
$ lxm plan config/dev.yaml
Plan: 0 to create, 0 to update, 0 to recreate, 0 to delete, 1 noop across 1 manifest(s)
Recipes: 2 to run, 2 unchanged
  run_recipe extra on recipe-demo (new)
  run_recipe reconcile on recipe-demo (rerun: always)

# 3. Remove a recipe: only the stale key is forgotten.
$ lxm plan config/dev.yaml
Plan: 0 to create, 0 to update, 0 to recreate, 0 to delete, 1 noop across 1 manifest(s)
Recipes: 1 to run, 2 unchanged, 1 to forget
  run_recipe reconcile on recipe-demo (rerun: always)
  forget_recipe recipes_hello_sh on recipe-demo (removed)
```

* **Order is state, but only relative order matters.** The declared order is stored in
  `user.lxm.recipe.order`. A change in the **relative order** of the recipes that are present both
  before and after the edit makes the next `plan` print one
  `reorder_recipes <recipe> on <instance> (order)` line per declared recipe, and the next apply
  re-runs **every declared recipe in the new order** (per-recipe digests cannot express order).
  Pin the order deliberately; don't reorder for cosmetics.
* **Adding and removing do not re-run survivors.** Adding a recipe at the front, middle, or end
  plans `run_recipe <recipe> on <instance> (new)` for the added recipe only. Removing one plans
  `forget_recipe <recipe> on <instance> (removed)` only. Survivors stay unchanged — membership
  changes are not reorder drift.
* **A failed or deferred reorder is retried.** The order key is written only once the reorder is
  settled (all selected recipes completed). A failure, an interrupt, or a stop-deferred reorder
  keeps the old order value, so the next apply retries the reorder.
* **Removal is cleaned up.** Removing a recipe from the manifest makes the next plan print
  `forget_recipe <id> on <instance> (removed)`; apply deletes the stale
  `user.lxm.recipe.*.hash` key without executing anything or taking a snapshot. The key is no
  longer visible in `lxm status` after that apply.
* **Stopped instances.** If a recipe needs to run but the instance is stopped, apply warns
  `<type> "<name>" is not running; skipping N recipe(s)`, reconciles stale keys, and writes no
  digest or order key so the next apply after starting the instance runs it. A step that itself
  stops the guest (`stop`, `state: stopped`, `--no-start`) warns
  `<type> "<name>" is not running after the planned stop; skipping N recipe(s)`. Dry runs predict
  the same names, skip count and warning. A stopped **recreate** clears the skipped digests because
  the rebuild already replaced the root filesystem.

  ```text
  $ lxm plan config/dev.yaml
  Plan: 0 to create, 0 to update, 0 to recreate, 0 to delete, 1 to stop, 0 noop across 1 manifest(s)
  Recipes: 2 to run, 1 unchanged
    run_recipe user-setup on recipe-demo (changed 00fa621f→def16580)
    run_recipe reconcile on recipe-demo (rerun: always)
  $ lxm apply config/dev.yaml --dry-run
  Dry-run: 1 change(s) would apply across 1 instance(s); 0 unchanged
  Warning: container "recipe-demo" is not running after the planned stop; skipping 2 recipe(s)
  ```

  The real apply prints the same warning and reports no recipe run; a later apply without
  `state: stopped` starts the guest and runs the deferred recipe.
* **Upgrading lxm does not re-run recipes.** Digests written by older versions (bare 64-hex SHA-256)
  are accepted when they still match and are upgraded to `v2:<hex>` in place, without executing the
  recipe.

## 7. Recipe metadata files

Beyond inline groups, a recipe may be a YAML **metadata file** validated against the `lxm/recipe/v1`
schema. It wraps one or more scripts with env, retry, sudo, and snapshot settings:

```yaml
# config/recipes/install-mise.yaml
schema: lxm/recipe/v1
name: install-mise
run_as: dev
env:
  MISE_INSTALL_DIR: /opt/mise
sudo: true
snapshot: true
retries: 2
scripts:
  - install-mise.sh
```

Refer to it from the manifest by path instead of a script:

```yaml
recipes:
  - recipes/install-mise.yaml
```

* `name` — used for the idempotency hash key (`user.lxm.recipe.install-mise.hash`).
* `run_as` — defaults to the user who runs the recipe.
* `env` — passed to the script via the provider exec API environment map (never shell-interpolated).
  Keys must match `^[a-zA-Z_][a-zA-Z0-9_]*$` or compilation fails with `exit 3`.
* `sudo` — explicit opt-in to passwordless sudo for the script.
* `snapshot` — set `false` to skip the pre-recipe snapshot for this recipe.
* `retries` — number of retries on transient execution failure.
* `scripts` — script bodies referenced by this metadata file, resolved relative to the metadata file.

The effective run-as (metadata `run_as` → group `run_as` → `root`; there is no fallback to the
manifest `user` — the loader materialises `run_as: root` when a group omits it) and the other execution
parameters are part of the recipe's digest, so changing them re-runs that recipe on the next apply.

## When things go wrong

| Error | Cause | Fix |
|---|---|---|
| `reading script file "..." no such file or directory` | Script path does not resolve relative to the manifest | Check the path; it resolves from the manifest's directory. `plan` and `apply` both fail with exit `3` before mutating anything. |
| `invalid POSIX environment variable key "1BADKEY"` | A recipe `env` key is not a valid identifier | Rename the key to match `[a-zA-Z_][a-zA-Z0-9_]*`. |
| `recipe hash key collision on instance ...` | Two recipes map to the same `user.lxm.recipe.<id>.hash` key (e.g. `a-b.sh` and `a_b.sh`) | Rename one script or give it a metadata `name`. |
| `rebuild: WARNING — all instance snapshots will be permanently destroyed (requires --force)` | A recreate is needed and snapshots exist | Take a manual snapshot, then re-apply with `--force` knowingly. |
| Recipe keeps failing with `exit 6` | The script exits non-zero inside the instance | Check the script's stderr; scripts run via `/bin/bash -l -c`. Digests are saved only for recipes that completed, so re-running apply retries just the failed recipe. |
| `status` shows a hash key for a recipe you removed | The removal has not been applied yet | Run `lxm plan` (it prints `forget_recipe`) and `lxm apply`; the stale key is deleted without executing anything. |
| Plan shows `run_recipe ... (changed ...)` after an edit you did not make | Something changed the script or the effective run-as | Inspect with `lxm diff`; the old→new digest pair tells you which recipe drifted. Commit the intended state and apply. |

## Next steps

* [Snapshots & Rollback](snapshots-and-rollback.md) — undo a recipe run with the pre-recipe snapshot.
* [Cloud-Init Bootstrapping](cloud-init-bootstrapping.md) — run setup before recipes via cloud-init, and how `wait.exec` fails closed on images without it.
* [Manifest Reference](../reference/manifest.md#recipes) — the full recipes field reference.
