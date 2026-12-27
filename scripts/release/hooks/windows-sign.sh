#!/usr/bin/env bash
set -euo pipefail
umask 077
dir=$(mktemp -d)
trap 'rm -rf -- "$dir"' EXIT
python3 "$(dirname "$0")/credentials.py" METIQ_WINDOWS_SIGN_CREDENTIALS "$dir"
for executable; do
  osslsigncode sign -pkcs12 "$dir/certificate.p12" -readpass "$dir/password" \
    -h sha256 -n Metiq -ts https://timestamp.digicert.com -in "$executable" -out "$dir/signed.exe"
  osslsigncode verify -CAfile /etc/ssl/certs/ca-certificates.crt \
    -TSA-CAfile /etc/ssl/certs/ca-certificates.crt -in "$dir/signed.exe"
  mv -- "$dir/signed.exe" "$executable"
done
