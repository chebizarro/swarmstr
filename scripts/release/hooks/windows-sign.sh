#!/usr/bin/env bash
set -euo pipefail
umask 077
dir=$(mktemp -d)
trap 'rm -rf -- "$dir"' EXIT
here=$(cd -- "$(dirname -- "$0")" && pwd -P)
python3 "$here/credentials.py" METIQ_WINDOWS_SIGN_CREDENTIALS "$dir"
fingerprint=$(openssl pkcs12 -in "$dir/certificate.p12" -passin "file:$dir/password" -clcerts -nokeys \
  | openssl x509 -outform DER | openssl dgst -sha256 -r | awk '{print $1}')
python3 - "$here/../../../internal/releasetrust/release-identity.json" "$fingerprint" <<'PY'
import json, re, sys
with open(sys.argv[1]) as source:
    pins = json.load(source)['windows_signer_sha256']
if (not pins or not all(re.fullmatch(r'[0-9a-fA-F]{64}', pin) for pin in pins)
        or sys.argv[2].lower() not in [pin.lower() for pin in pins]):
    sys.exit('Authenticode signing certificate does not match a pinned release identity')
PY
for executable; do
  osslsigncode sign -pkcs12 "$dir/certificate.p12" -readpass "$dir/password" \
    -h sha256 -n Metiq -ts https://timestamp.digicert.com -in "$executable" -out "$dir/signed.exe"
  osslsigncode verify -CAfile /etc/ssl/certs/ca-certificates.crt \
    -TSA-CAfile /etc/ssl/certs/ca-certificates.crt -in "$dir/signed.exe"
  mv -- "$dir/signed.exe" "$executable"
done
