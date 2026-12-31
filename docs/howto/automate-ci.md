# Automating in CI

This guide shows you how to drive lxm from CI/CD pipelines and scripts: machine-readable JSON, exit-code branching, dry-run previews, and the environment overrides that make headless runs deterministic.

## Prerequisites

* lxm installed in the pipeline ([Installation](../getting-started/installation.md))
* A fleet in the repository ([Authoring Manifests](author-manifests.md))
* [Results & Exit Codes](../reference/results-and-exit-codes.md) — the envelope and catalog

## 1. Use the JSON envelope

Every non-interactive command emits one `lxm/result/v1` JSON document on stdout with `--format json`. Logging stays on stderr, so stdout is always clean parseable JSON:

```text
$ lxm plan docs/examples/absent-demo.yaml --format json
{
  "schema": "lxm/result/v1",
  "command": "plan",
  "ok": true,
  "target": "docs/examples/absent-demo.yaml",
  "plan": {
    "summary": {
      "create": 0,
      "delete": 0,
      "noop": 1,
      "recreate": 0,
      "start": 0,
      "stop": 0,
      "update": 0
    },
    "steps": [
      {
        "container": "absent-demo",
        "action": "noop",
        "changed": false,
        "wait_policy": {
          "Agent": "",
          "CloudInit": "10m",
          "Network": "60s",
          "Exec": "",
          "Poll": "5s",
          "Required": true
        },
        "config_base_dir": "/mnt/devel/tools/lxm/docs/examples"
      }
    ]
  },
  "results": [],
  "warnings": [],
  "errors": [],
  "exit_code": 0
}
```

The `ok` field is `true` if and only if `exit_code` is `0`, and arrays/maps are always `[]`/`{}` — never `null`. See the [envelope reference](../reference/results-and-exit-codes.md) for the full field list.

## 2. Branch on exit codes

The categorized exit codes (0–8) are the shell contract:

```bash
lxm plan config/ --format json > plan.json
case $? in
  0)   echo "plan computed" ;;
  3)   echo "config error"; exit 1 ;;
  5)   echo "nothing to reconcile"; exit 0 ;;
  *)   echo "lxm failed"; exit 1 ;;
esac
```

Branching on `5` is the standard "no-op" signal for pipelines: an empty selector match means there is nothing to do, not a failure.

## 3. Read the summary and errors with jq

Because the envelope shape never changes, `jq` recipes are stable across commands:

```bash
# gate on "nothing to create" (create also counts network/OVS creates)
jq -e '.plan.summary.create == 0' plan.json > /dev/null || echo "resources will be created"

# gate on any executable change across planes (network, raw-OVS and host-route steps are folded
# into the summary — do not look only at the instance counters)
jq -e '([.plan.summary[]] | add) - .plan.summary.noop == 0' plan.json > /dev/null \
  || echo "changes will be applied"

# recipe drift is reported separately: recipe-only changes leave the instance action noop
jq -e '.plan.summary_details.recipes_to_run // 0 > 0' plan.json > /dev/null \
  && echo "recipes would run: $(jq -r '.plan.summary_details.recipes_to_run' plan.json)"

# host-route drift: any changed route step? (observations are changed:false and never count)
jq -e '[.plan.route_steps[]? | select(.changed)] | length == 0' plan.json > /dev/null \
  || echo "route changes pending"

# print the first error message
jq -r '.errors[0].message' plan.json

# detect retryable (ETag drift) errors
jq -e '.errors[] | select(.retryable == true)' plan.json > /dev/null \
  && echo "drift — re-plan and re-apply" || echo "clean"
```

## 4. Preview before you mutate

Pipelines should `plan` first and `apply` only when the plan is acceptable:

```bash
lxm plan config/ --format json > plan.json
[ "$(jq -r '.exit_code' plan.json)" = 0 ] || exit 1

# fail the pipeline if any destructive action is planned
jq -e '.plan.summary.delete == 0 and .plan.summary.recreate == 0' plan.json > /dev/null \
  || { echo "destructive changes planned; aborting"; exit 1; }

lxm apply config/ --yes
```

After an apply, the headline and envelope carry the recipe/network work, and a route fleet appends
`; N host-route step(s)`:

```text
Applied 1 change(s) across 1 instance(s); 0 unchanged; 2 network step(s); 1 recipe(s) run
Applied 1 change(s) across 1 instance(s); 1 unchanged; 1 host-route step(s)
```

```bash
# fail the job if a network step failed
lxm apply config/ --yes --format json | jq -e '[.network_results[] | select(.ok != true)] | length == 0'

# fail the job if a host-route step failed (ok=false includes a failed post-apply FIB verification)
jq -e '[.route_results[]? | select(.ok != true)] | length == 0' result.json

# list what recipes actually ran
jq -r '.results[] | select((.recipes_run // []) | length > 0) | "\(.container): \(.recipes_run | join(", "))"'
```

`apply` also honors the global `--dry-run` flag, which computes the plan and prints the summary without mutating anything — useful as a pipeline smoke test:

```bash
lxm apply config/ --dry-run
```

### Bind the apply to the reviewed plan

`lxm plan` ends with a deterministic `Plan SHA-256: <hex>` line (JSON: `plan.sha256`). Pass that
digest to `apply --expect-plan-sha256` and the apply recomputes the digest of its **fresh** plan,
aborting with exit `4` before the confirmation gate and before any mutation when the manifests or
live state changed what it would do:

```bash
sha=$(lxm plan config/ --format json | jq -r '.plan.sha256')
lxm plan config/ > plan.txt            # the preview a human reviews

# ... review plan.txt, then apply exactly the reviewed plan ...
lxm apply config/ --expect-plan-sha256 "$sha" --yes
```

The digest binds the mutations `apply` would perform plus the resolved targeting plane
(`--provider`/`--remote`/`--project`/`--target`) and deliberately ignores volatile content — live
ETags, warnings, the `--wait` policy, recipe preview annotations, offline marking — so unrelated
metadata drift does not trip the gate while any real plan change does. A mismatch names both digests
and exits `4` with no mutation; a malformed digest is exit `2`. Re-run the plan with the same
targeting and re-approve.

### Daemon-less runners: `plan --offline`

`plan` and `diff` read live state by default and **fail closed** (exit `4`) when a provider was
reached but its inventory cannot be read — a half-read fleet is never planned as "everything is
create". On a CI runner with no provider socket, pass `--offline` to compute a manifests-only
preview: JSON carries `plan.offline: true`, `warnings[]` carries the deterministic
`offline plan: live provider state was not read …` notice, and the exit code stays `0`. Because
`plan.offline` is excluded from the digest, an offline plan and a live plan that agree on the
mutations produce the same digest — but an offline plan cannot see live drift, so review a live plan
whenever a provider is reachable.

### Pre-approve destructive plans with `--yes`

`apply` asks for confirmation on stderr before executing a plan that deletes or recreates objects:

`Plan will delete 2 object(s) and recreate 1 object(s). Apply this plan? [y/N]: `

The prompt lists each destructive kind it found, and host-route `delete_route` steps count as
destructive too (for example `Plan will delete 1 object(s) and delete 2 host route(s). Apply this
plan? [y/N]: `).

Only `y`/`yes` (case-insensitive) proceeds; anything else — including just Enter or EOF — cancels with exit `1` and no object is changed.

This gate is **skipped entirely when stdin is not a terminal**, so every CI job, cron run, and piped command applies without prompting exactly as before. It is also skipped for `--dry-run` and `--format json`, and pre-approved with `--yes`/`-y`, `--auto-approve`, or `LXM_AUTO_APPROVE=1`.

If a job allocates a TTY (for example `ssh -t` from a runner, or `docker run -it`), the prompt would block the job. Pass the approval explicitly instead — `lxm plan && lxm apply --yes` keeps the plan visible in the log and the approval visible on the command line:

```bash
lxm plan config/ > plan.txt
cat plan.txt
lxm apply config/ --yes
```

`LXM_AUTO_APPROVE=1` is the environment equivalent when you cannot change the command line. Prefer the flag so the approval intent is auditable in the job definition.

## 5. Make runs deterministic

* **Scoped selectors.** Target exactly what the job should reconcile: `lxm apply config/ -g web`. A group that no longer exists yields exit `5` — fail the job rather than silently touching the whole fleet.
* **Readiness env override.** `LXM_WAIT_REQUIRED` overrides the manifest's `wait.required` for a single run, so a pipeline can force fail-closed readiness without editing manifests:

```bash
LXM_WAIT_REQUIRED=true lxm apply config/
```

* **Isolated known-hosts file.** CI runners should keep `lxm ssh`'s host keys isolated with `LXM_KNOWN_HOSTS_FILE`, so jobs never race on the default file:

```bash
export LXM_KNOWN_HOSTS_FILE="$RUNNER_TEMP/known_hosts"
```

See [Environment Variables](../reference/environment-variables.md) for the full list of what the binary actually reads.

## 6. A complete GitHub Actions job

```yaml
name: reconcile-fleet
on:
  schedule:
    - cron: "0 2 * * *"
  workflow_dispatch:

jobs:
  reconcile:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4

      - name: Install lxm
        run: |
          curl -sLO "https://github.com/aiyor/lxm/releases/download/v0.1.0/lxm_0.1.0_linux_amd64.tar.gz"
          tar -xzf lxm_0.1.0_linux_amd64.tar.gz
          sudo install -m 0755 lxm /usr/local/bin/

      - name: Validate manifests
        run: lxm compile config/

      - name: Plan (fail on destructive)
        run: |
          lxm plan config/ --format json > plan.json
          jq -e '.exit_code == 0' plan.json
          jq -e '.plan.summary.delete == 0 and .plan.summary.recreate == 0' plan.json

      - name: Apply
        run: |
          export LXM_WAIT_REQUIRED=true
          lxm apply config/ --yes
```

Adjust the release version to the one you install.

## When things go wrong

| Error | Cause | Fix |
|---|---|---|
| `invalid format "yaml", expected text|json` | Wrong `--format` value | Use `text` or `json`. |
| `interactive command ssh rejects --format json` | `--format json` on `ssh`/`shell` | Do not pass `--format` to interactive commands (exit 2 by design). |
| Exit `5` on an empty fleet | Selector matched nothing | Treat `5` as "nothing to do" or widen the selector. |
| Envelope is `null` when a command fails | An exit path did not emit JSON | Check the command wrote to stdout; usage errors from cobra may not emit an envelope. |
| `retryable: true` on an apply error | ETag drift (external change) | Re-run `plan` then `apply` in the same job. |
| `apply cancelled; the plan was not executed` (exit `1`) | The destructive-plan prompt was answered with anything but `y`/`yes` (Enter and EOF also cancel) | Re-run and answer `y`, or pass `--yes` / `LXM_AUTO_APPROVE=1` when the plan is intended. |
| `plan digest mismatch: the reviewed plan is … but the current state plans …` (exit `4`) | Manifests or live state changed what apply would do (or the digest was produced with different targeting/flags) | Re-run `plan` with the same targeting, review it, apply with the new `plan.sha256`. |
| `no provider is reachable (…); pass --offline to compute a daemon-less preview` (exit `4`) | `plan`/`diff` failed closed instead of pretending an unreadable fleet is empty | Fix the provider connection, or pass `--offline` for an authoring preview (never as a live drift check). |
| `.plan.offline` is `true` unexpectedly | The command ran with `--offline` | Remove `--offline` when the runner has a provider socket; check `--remote`/`--provider`. |

## Next steps

* [Results & Exit Codes](../reference/results-and-exit-codes.md) — envelope and exit-code reference.
* [Environment Variables](../reference/environment-variables.md) — compile-time vs runtime `LXM_*`.
* [Targeting with Selectors](fleet-selectors.md) — scoped fleet operations.
