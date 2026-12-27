#!/usr/bin/env bash
set -euo pipefail
here=$(cd -- "$(dirname -- "$0")" && pwd -P)
tag=$1 candidate=$2
identity=$(python3 -B "$here/metadata.py" identity -- "$tag")
read -r _ _ commit _ <<< "$identity"
go run ./cmd/release-trust verify "$tag" "$commit" "$candidate"

# Rebuild the exact matrix independently from the downloaded payloads. Include
# no unchecked files in the publication candidate.
scratch=$(mktemp -d "$(dirname -- "$candidate")/.verify.XXXXXXXX")
trap 'rm -rf -- "$scratch"' EXIT
mkdir -- "$scratch/assets" "$scratch/bootstrap"
for file in "$candidate"/* "$candidate"/.[!.]* "$candidate"/..?*; do
  [[ -e $file || -L $file ]] || continue
  [[ -f $file && ! -L $file ]]
  case ${file##*/} in
    manifest.json|manifest.json.sig|appcast-amd64.xml|appcast-arm64.xml|install.sh|install.ps1) ;;
    *) ln -- "$file" "$scratch/assets/${file##*/}" ;;
  esac
done
python3 -B "$here/metadata.py" manifest --signed -- "$tag" "$scratch/assets"
cmp "$candidate/manifest.json" "$scratch/assets/manifest.json"
python3 -B "$here/render-installers.py" "$scratch/bootstrap"
for name in install.sh install.ps1; do cmp "$candidate/$name" "$scratch/bootstrap/$name"; done
