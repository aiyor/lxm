#!/bin/bash
# Example recipe: system-level bootstrap. Runs as root and is idempotent, so
# re-running it (after a script change, --force, or rerun: always) is safe.
set -euo pipefail

if ! command -v jq >/dev/null 2>&1; then
  apt-get update -qq
  apt-get install -y -qq jq
fi

echo "bootstrap complete"
