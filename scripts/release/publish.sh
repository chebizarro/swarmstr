#!/usr/bin/env bash
set -euo pipefail
tag=$1 candidate=$2
here=$(cd -- "$(dirname -- "$0")" && pwd -P)
test "$GH_REPO" = "$(jq -er .repository "$here/../../internal/releasetrust/release-identity.json")"
# Atomically make the verified draft visible and set latest in a single update.
# If upload or receipt verification fails, leave the draft unpublished for owner inspection.
flags=(--draft)
latest=true
if [[ $tag == *-* ]]; then flags+=(--prerelease); latest=false; fi
# The unsigned Linux prerelease lane prepends its banner to the generated notes.
if [[ -n ${RELEASE_NOTES_PREFIX:-} ]]; then
  [[ $tag == *-* ]] || { echo 'release notes prefix is only for prereleases' >&2; exit 1; }
  flags+=(--notes "$RELEASE_NOTES_PREFIX")
fi
gh release create "$tag" --verify-tag --title "$tag" --generate-notes "${flags[@]}" -- "$candidate"/*
release=$(gh release view "$tag" --json databaseId,isDraft,tagName)
id=$(jq -er --arg tag "$tag" 'select(.isDraft and .tagName == $tag).databaseId' <<< "$release")
gh api --paginate --slurp "repos/$GH_REPO/releases/$id/assets" |
  python3 -c '
import hashlib, json, pathlib, sys
files = sorted(pathlib.Path(sys.argv[1]).iterdir())
assets = [asset for page in json.load(sys.stdin) for asset in page]
if sorted(asset["name"] for asset in assets) != [path.name for path in files]:
    sys.exit("draft has missing, extra or duplicate assets")
by_name = {asset["name"]: asset for asset in assets}
for path in files:
    with path.open("rb") as payload:
        digest = "sha256:" + hashlib.file_digest(payload, "sha256").hexdigest()
    asset = by_name[path.name]
    if (asset["state"], asset["size"], asset["digest"]) != ("uploaded", path.stat().st_size, digest):
        sys.exit("uploaded asset does not match candidate: " + path.name)
' "$candidate"
gh api --method PATCH "repos/$GH_REPO/releases/$id" -F draft=false -f make_latest="$latest" >/dev/null
