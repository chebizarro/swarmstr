#!/usr/bin/env bash
# Smoke test for metiq install.sh.
#
# When METIQ_INSTALL_SKIP_DOWNLOAD=1 the binary is expected to already be
# present at /usr/local/bin/metiqd (mounted by the CI job).
set -euo pipefail

INSTALL_URL="${METIQ_INSTALL_URL:-https://raw.githubusercontent.com/chebizarro/swarmstr/master/scripts/install.sh}"
SKIP_DOWNLOAD="${METIQ_INSTALL_SKIP_DOWNLOAD:-0}"
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"

# shellcheck source=../install-sh-common/verify.sh
source "$SCRIPT_DIR/../install-sh-common/verify.sh"

echo "==> Validate install.sh syntax"
if command -v shellcheck &>/dev/null; then
  curl -fsSL "$INSTALL_URL" -o /tmp/install.sh
  shellcheck -S warning /tmp/install.sh
  echo "shellcheck passed"
else
  curl -fsSL "$INSTALL_URL" | bash -n
  echo "bash -n syntax check passed"
fi

if [[ "$SKIP_DOWNLOAD" == "1" ]]; then
  echo "==> Skip download (METIQ_INSTALL_SKIP_DOWNLOAD=1)"
  echo "==> Verify pre-installed binary"
  verify_binary metiqd
else
  echo "==> Run install script"
  curl -fsSL "$INSTALL_URL" | bash

  echo "==> Verify installed binary"
  verify_binary metiqd
  verify_binary metiqd
fi

echo "OK"
