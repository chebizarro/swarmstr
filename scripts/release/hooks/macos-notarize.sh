#!/usr/bin/env bash
set -euo pipefail
umask 077
dir=$(mktemp -d)
trap 'rm -rf -- "$dir"' EXIT
python3 "$(dirname "$0")/credentials.py" METIQ_MAC_NOTARY_CREDENTIALS "$dir"
upload=$1
if [[ $upload == *.app ]]; then
  upload="$dir/app.zip"
  ditto -c -k --keepParent "$1" "$upload"
fi
xcrun notarytool submit "$upload" --wait --key "$dir/AuthKey.p8" \
  --key-id "$(cat "$dir/key-id")" --issuer "$(cat "$dir/issuer")" --output-format json > "$dir/result.json"
python3 -c 'import json,sys; sys.exit(0 if json.load(sys.stdin)["status"] == "Accepted" else "Notarization not accepted")' < "$dir/result.json"
xcrun stapler staple "$1"
xcrun stapler validate "$1"
