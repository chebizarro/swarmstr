#!/usr/bin/env bash
set -euo pipefail
here=$(cd -- "$(dirname -- "$0")" && pwd -P)
ref=$1 target=$2 stage=$3 assets=$4 mode=${5:-unsigned}
identity=$(python3 -B "$here/metadata.py" identity -- "$ref")
read -r tag _ _ epoch <<< "$identity"

hook() {
  local script="$here/hooks/$1.sh"
  shift
  [[ -f $script ]] || { echo "Credentials present but adapter missing: $script" >&2; exit 1; }
  bash "$script" "$@"
}

sign=0
case $mode in
  unsigned) echo "$target: signing and notarization skipped (unsigned build)";;
  --sign)
    [[ $ref != --dry-run* ]] || { echo 'Signing is not allowed for dry runs' >&2; exit 2; }
    sign=1;;
  *) exit 2;;
esac

suffix=tar.gz
case $target in
  darwin-*)
    if [[ $sign == 1 ]]; then
      : "${METIQ_MAC_SIGN_CREDENTIALS:?required}" "${METIQ_MAC_NOTARY_CREDENTIALS:?required}"
      # Adapter signs these standalone executables, then the enclosing app,
      # preserving the helper signatures inside it.
      hook macos-sign "$stage/bin" "$stage/image/Metiq.app"
      hook macos-notarize "$stage/image/Metiq.app"
    else
      echo "$target: Developer ID signing skipped (unsigned build)"
    fi
    dmg="$assets/Metiq-$tag-$target.dmg"
    COPYFILE_DISABLE=1 hdiutil create -quiet -format UDZO -fs HFS+ -volname Metiq \
      -srcfolder "$stage/image" "$dmg"
    if [[ $sign == 1 ]]; then
      hook macos-notarize "$dmg"
    else
      echo "$target: notarization/stapling skipped (unsigned build)"
    fi
    ;;
  windows-*)
    suffix=zip
    if [[ $sign == 1 ]]; then
      : "${METIQ_WINDOWS_SIGN_CREDENTIALS:?required}"
      hook windows-sign "$stage/bin/metiq.exe" "$stage/bin/metiqd.exe"
    else
      echo "$target: Authenticode skipped (unsigned build)"
    fi
    ;;
  linux-*) ;;
  *) exit 2;;
esac
python3 -B "$here/metadata.py" archive "$stage/bin" "$assets/metiq-$tag-$target.$suffix" "$epoch"
