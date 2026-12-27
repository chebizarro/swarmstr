#!/usr/bin/env bash
set -euo pipefail
: "${METIQ_RELEASE_RSA_PRIVATE_KEY:?missing release RSA private key}"
# Exact manifest bytes, detached binary PKCS#1 v1.5/SHA-256 signature.
# Keep private material off disk and out of child argv and environment.
key=$METIQ_RELEASE_RSA_PRIVATE_KEY
unset METIQ_RELEASE_RSA_PRIVATE_KEY
openssl dgst -sha256 -sign <(printf '%s\n' "$key") \
  -out "$1/manifest.json.sig" "$1/manifest.json"
