#!/bin/bash
# Example recipe: user-level setup. Runs as the manifest `user` (dev).
set -euo pipefail

mkdir -p "$HOME/workspace"
echo "user setup complete for $(id -un)"
