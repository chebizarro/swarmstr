#!/usr/bin/env bash
# Generate the pinned native amalgamation (macOS, Linux, or the MSYS2 shell).
set -euo pipefail
out=$1
scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT
url=https://codeload.github.com/sqlcipher/sqlcipher/tar.gz/refs/tags/v4.14.0
hash=67fb27e967a4a6968c0905691c89c908e7250dddc581b887c19ef981c737e473
curl --fail --location --silent --show-error "$url" -o "$scratch/source.tar.gz"
if command -v sha256sum >/dev/null; then
    actual=$(sha256sum "$scratch/source.tar.gz")
else
    actual=$(shasum -a 256 "$scratch/source.tar.gz")
fi
if [[ ${actual%% *} != "$hash" ]]; then
    echo 'SQLCipher source checksum mismatch' >&2
    exit 1
fi
mkdir "$scratch/src" "$scratch/build"
tar -xzf "$scratch/source.tar.gz" -C "$scratch/src" --strip-components=1
(cd "$scratch/build"; "$scratch/src/configure" --disable-tcl --disable-load-extension; make sqlite3.c)
cp "$scratch/build/sqlite3.c" "$out"
