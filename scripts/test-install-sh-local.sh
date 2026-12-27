#!/usr/bin/env bash
# Real stdin bootstrap and updater against a local HTTPS fixture.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
exec python3 -B "$ROOT/scripts/release/installer-e2e.py"
