#!/usr/bin/env bash
set -euo pipefail
umask 077
dir=$(mktemp -d)
trap 'rm -rf -- "$dir"' EXIT
python3 "$(dirname "$0")/credentials.py" METIQ_MAC_NOTARY_CREDENTIALS "$dir"
xcrun notarytool submit "$1" --wait --key "$dir/AuthKey.p8" \
  --key-id "$(cat "$dir/key-id")" --issuer "$(cat "$dir/issuer")" --output-format json > "$dir/result.json"
python3 -c 'import json,sys; sys.exit(0 if json.load(sys.stdin)["status"] == "Accepted" else "Notarization not accepted")' < "$dir/result.json"
xcrun stapler staple "$1"
xcrun stapler validate "$1"
